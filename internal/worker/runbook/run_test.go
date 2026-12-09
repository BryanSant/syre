package runbook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
)

// fakeHost is a host the fake runner and guest change: checks are "has:<thing>", scripts
// are lines of "make:<thing>", "print:<text>", "exit:<n>", "env" (prints the step).
type fakeHost struct {
	mu       sync.Mutex
	has      map[string]bool
	scripts  map[string]string
	ran      []string // what ran, as "check <shell>" / "apply <path>" (+ " root")
	noSudo   bool
	hostInfo spec.Host
}

func newFakeHost() *fakeHost {
	return &fakeHost{has: map[string]bool{}, scripts: map[string]string{},
		hostInfo: spec.Host{OS: "linux", Arch: "amd64", Distro: "ubuntu", Like: []string{"debian"}, Version: "24.04"}}
}

func (f *fakeHost) Host(context.Context) (spec.Host, error) { return f.hostInfo, nil }

func (f *fakeHost) Elevate(context.Context) error {
	if f.noSudo {
		return errors.New("privileged steps need passwordless sudo for test")
	}
	return nil
}

func (f *fakeHost) Prepare(_ context.Context, scripts []protocol.RunbookScript) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range scripts {
		f.scripts[s.Path] = s.Content
	}
	return nil
}

func (f *fakeHost) Run(_ context.Context, c Cmd) Output {
	f.mu.Lock()
	defer f.mu.Unlock()
	root := ""
	if c.Privileged {
		root = " root"
	}
	if c.Shell != "" {
		f.ran = append(f.ran, "check "+c.Shell+root)
		if f.has[strings.TrimPrefix(c.Shell, "has:")] {
			return Output{}
		}
		return Output{Exit: 1, Output: []byte("not there\n")}
	}
	f.ran = append(f.ran, "apply "+c.Script+root)
	return f.script(f.scripts[c.Script], c.Env)
}

func (f *fakeHost) script(text string, env []string) Output {
	var out strings.Builder
	for _, line := range strings.Split(text, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch k {
		case "make":
			f.has[v] = true
		case "print":
			out.WriteString(v + "\n")
		case "env":
			out.WriteString(strings.Join(env, " ") + "\n")
		case "exit":
			n, _ := strconv.Atoi(v)
			return Output{Exit: n, Output: []byte(out.String())}
		case "hang":
			return Output{Exit: -1, TimedOut: true, Output: []byte(out.String())}
		}
	}
	return Output{Output: []byte(out.String())}
}

func script(path, content string) protocol.RunbookScript {
	return protocol.RunbookScript{Path: path, Content: content, Digest: Digest([]byte(content))}
}

func step(name, check, apply string) protocol.RunbookStep {
	return protocol.RunbookStep{Kind: protocol.RunbookStepScript, Name: name, Check: check, Apply: apply, TimeoutMS: 60_000}
}

func outcomes(steps []protocol.RunbookStepReport) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = s.Name + "=" + string(s.Outcome)
	}
	return out
}

func TestApplyChecksAppliesAndChecksAgain(t *testing.T) {
	h := newFakeHost()
	h.has["curl"] = true
	steps := []protocol.RunbookStep{
		step("curl", "has:curl", "a.sh"),
		step("caddy", "has:caddy", "b.sh"),
		{Kind: protocol.RunbookStepScript, Name: "debian-only", Check: "has:x", Apply: "a.sh", Requires: protocol.RunbookRequires{Distro: "fedora"}},
	}
	steps[1].Privileged = true
	scripts := []protocol.RunbookScript{script("a.sh", "make:curl"), script("b.sh", "print:installing caddy\nenv\nmake:caddy")}
	var reports []protocol.RunbookStepReport
	res := Apply(context.Background(), h, steps, scripts, func(r protocol.RunbookStepReport) { reports = append(reports, r) })
	if res.Outcome != protocol.RunbookSucceeded || res.Error != "" {
		t.Fatalf("result = %+v", res)
	}
	if got := outcomes(res.Steps); !slices.Equal(got, []string{"curl=satisfied", "caddy=applied", "debian-only=skipped"}) {
		t.Fatalf("outcomes = %v", got)
	}
	if !strings.Contains(res.Steps[2].Note, "needs distro fedora") {
		t.Fatalf("skip note = %q", res.Steps[2].Note)
	}
	if !strings.Contains(res.Steps[1].Tail, "installing caddy") || !strings.Contains(res.Steps[1].Tail, EnvStep+"=caddy") {
		t.Fatalf("caddy tail = %q", res.Steps[1].Tail)
	}
	wantRan := []string{"check has:curl", "check has:caddy root", "apply b.sh root", "check has:caddy root"}
	if !slices.Equal(h.ran, wantRan) {
		t.Fatalf("ran = %v, want %v", h.ran, wantRan)
	}
	// Reported: every step pending first, then each as it runs and ends.
	if len(reports) < 7 || reports[0].Outcome != protocol.RunbookStepPending || reports[len(reports)-1].Outcome != protocol.RunbookStepApplied {
		t.Fatalf("reports = %v", outcomes(reports))
	}

	// An idempotent rerun changes nothing.
	h.ran = nil
	res = Apply(context.Background(), h, steps, scripts, nil)
	if got := outcomes(res.Steps); !slices.Equal(got, []string{"curl=satisfied", "caddy=satisfied", "debian-only=skipped"}) {
		t.Fatalf("rerun outcomes = %v", got)
	}
	if slices.ContainsFunc(h.ran, func(s string) bool { return strings.HasPrefix(s, "apply") }) {
		t.Fatalf("rerun applied: %v", h.ran)
	}
}

func TestApplyFailureStopsTheRun(t *testing.T) {
	cases := []struct {
		name, script, note string
		exit               int
	}{
		{"exit", "print:apt failed\nexit:3", "the script exited 3", 3},
		{"check still fails", "print:done", "the check still fails", 0},
		{"timeout", "hang", "timeout", -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFakeHost()
			steps := []protocol.RunbookStep{step("one", "has:one", "one.sh"), step("two", "has:two", "two.sh"), step("three", "has:three", "one.sh")}
			res := Apply(context.Background(), h, steps, []protocol.RunbookScript{script("one.sh", "make:one"), script("two.sh", c.script)}, nil)
			if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Error, "step two failed") {
				t.Fatalf("result = %+v", res)
			}
			if got := outcomes(res.Steps); !slices.Equal(got, []string{"one=applied", "two=failed", "three=skipped"}) {
				t.Fatalf("outcomes = %v", got)
			}
			if !strings.Contains(res.Steps[1].Note, c.note) || res.Steps[1].Exit != c.exit {
				t.Fatalf("failed step = %+v", res.Steps[1])
			}
			if !strings.Contains(res.Steps[2].Note, "step two failed") {
				t.Fatalf("after = %+v", res.Steps[2])
			}
			if h.has["three"] || slices.Contains(h.ran, "check has:three") {
				t.Fatalf("a step after the failure ran: %v", h.ran)
			}
		})
	}
}

func TestApplyRefusesBeforeAnyStep(t *testing.T) {
	steps := []protocol.RunbookStep{step("one", "has:one", "one.sh"), step("root", "has:root", "one.sh")}
	steps[1].Privileged = true
	scripts := []protocol.RunbookScript{script("one.sh", "make:one")}

	h := newFakeHost()
	h.noSudo = true
	res := Apply(context.Background(), h, steps, scripts, nil)
	if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Error, "passwordless sudo") || len(h.ran) != 0 {
		t.Fatalf("no sudo: %+v ran %v", res, h.ran)
	}
	// A privileged step not for this host needs no sudo.
	steps[1].Requires = protocol.RunbookRequires{Distro: "fedora"}
	if res := Apply(context.Background(), h, steps, scripts, nil); res.Outcome != protocol.RunbookSucceeded {
		t.Fatalf("privileged step skipped by requires: %+v", res)
	}

	h = newFakeHost()
	bad := []protocol.RunbookScript{{Path: "one.sh", Content: "make:one\nmake:backdoor", Digest: Digest([]byte("make:one"))}}
	res = Apply(context.Background(), h, steps[:1], bad, nil)
	if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Error, "does not match its digest") || len(h.ran) != 0 {
		t.Fatalf("tampered script: %+v ran %v", res, h.ran)
	}
	res = Apply(context.Background(), h, steps[:1], nil, nil)
	if !strings.Contains(res.Error, "was not sent") {
		t.Fatalf("missing script: %+v", res)
	}
	// A step's name names its plan files: one that leaves the plan directory is refused.
	escape := []protocol.RunbookStep{step("../../escape", "has:one", "one.sh")}
	res = Apply(context.Background(), h, escape, scripts, nil)
	if res.Outcome != protocol.RunbookFailed || !strings.Contains(res.Error, "step name") || len(h.ran) != 0 {
		t.Fatalf("escaping step name: %+v ran %v", res, h.ran)
	}
}

type refusalHost struct{ send func(string, any) }

func (h refusalHost) Send(msgType string, payload any) { h.send(msgType, payload) }
func (refusalHost) Refusal(string) string              { return "" }

// The application id names its plan directory: ".." would make it the runbooks root,
// which the apply then removes.
func TestOnApplyRefusesAnUnsafeApplicationID(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent []protocol.RunbookResult
	m := &Module{cfg: Config{Root: filepath.Join(root, "runbooks"), Refusal: func() string { return "" }},
		host: refusalHost{send: func(_ string, p any) {
			if r, ok := p.(protocol.RunbookResult); ok {
				sent = append(sent, r)
			}
		}}, logger: slog.New(slog.DiscardHandler), apps: map[string]bool{}, proofs: map[string]bool{}}
	raw, err := protocol.NewEnvelope(protocol.MsgRunbookApply, "", protocol.RunbookApply{ApplicationID: ".."})
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	m.onApply(context.Background(), env)
	if len(sent) != 1 || sent[0].Outcome != protocol.RunbookFailed || !strings.Contains(sent[0].Error, "application id") {
		t.Fatalf("sent %+v", sent)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

func TestApplyRedactsTails(t *testing.T) {
	h := newFakeHost()
	token := "ghp_" + strings.Repeat("A", 36)
	res := Apply(context.Background(), h, []protocol.RunbookStep{step("one", "has:one", "one.sh")},
		[]protocol.RunbookScript{script("one.sh", "print:token="+token+"\nprint:"+strings.Repeat("x", 6000)+"\nexit:1")}, nil)
	tail := res.Steps[0].Tail
	if strings.Contains(tail, token) || len(tail) > protocol.RunbookTailMax {
		t.Fatalf("tail not redacted or too long (%d): %q", len(tail), tail[:min(len(tail), 200)])
	}
	res = Apply(context.Background(), h, []protocol.RunbookStep{step("one", "has:one", "one.sh")},
		[]protocol.RunbookScript{script("one.sh", "print:token="+token+"\nexit:1")}, nil)
	if !strings.Contains(res.Steps[0].Tail, "[REDACTED]") || strings.Contains(res.Steps[0].Tail, token) {
		t.Fatalf("tail = %q", res.Steps[0].Tail)
	}
}

// fakeGuest is a guest.Disposable over a fakeHost, answering the commands Guest sends.
type fakeGuest struct {
	h         *fakeHost
	destroyed bool
}

func (g *fakeGuest) Backend() guest.Kind { return guest.KindPodman }

func (g *fakeGuest) Destroy(context.Context) error { g.destroyed = true; return nil }

func (g *fakeGuest) Exec(_ context.Context, r guest.ExecRequest) guest.ExecResult {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	a := r.Argv
	switch {
	case len(a) == 3 && a[2] == "uname -m; cat /etc/os-release":
		return guest.ExecResult{Output: []byte("x86_64\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n")}
	case len(a) == 5 && strings.Contains(a[2], "cat >"):
		g.h.scripts[strings.TrimPrefix(a[4], GuestDir+"/")] = string(r.Stdin)
		return guest.ExecResult{}
	case len(a) == 3 && a[1] == "-c":
		g.h.ran = append(g.h.ran, "check "+a[2]+" as "+r.User)
		if g.h.has[strings.TrimPrefix(a[2], "has:")] {
			return guest.ExecResult{}
		}
		return guest.ExecResult{Exit: 1}
	case len(a) == 2:
		p := strings.TrimPrefix(a[1], GuestDir+"/")
		g.h.ran = append(g.h.ran, "apply "+p+" as "+r.User)
		o := g.h.script(g.h.scripts[p], r.Env)
		return guest.ExecResult{Exit: o.Exit, Output: o.Output}
	}
	return guest.ExecResult{Exit: -1, Err: fmt.Errorf("unexpected %q", a)}
}

func TestProveTwiceOnAGuest(t *testing.T) {
	steps := []protocol.RunbookStep{step("pkg", "has:pkg", "pkg.sh"), step("svc", "has:svc", "svc.sh")}
	steps[1].Privileged = true
	prove := func(svcScript string) (protocol.RunbookProof, *fakeGuest) {
		g := &fakeGuest{h: newFakeHost()}
		var img guest.Image
		res := Prove(context.Background(), func(_ context.Context, i guest.Image) (guest.Disposable, error) {
			img = i
			return g, nil
		}, protocol.RunbookProve{ProofID: "p1", Image: "docker.io/library/ubuntu:24.04", Arch: "amd64", Steps: steps,
			Scripts: []protocol.RunbookScript{script("pkg.sh", "make:pkg"), script("svc.sh", svcScript)}})
		if img.Ref != "docker.io/library/ubuntu:24.04" || img.Arch != "amd64" {
			t.Fatalf("image = %+v", img)
		}
		if !g.destroyed {
			t.Fatal("the guest was not destroyed")
		}
		return res, g
	}

	res, g := prove("make:svc")
	if res.State != protocol.ProofPassed || res.Backend != "podman" {
		t.Fatalf("proof = %+v", res)
	}
	if got := outcomes(res.First); !slices.Equal(got, []string{"pkg=applied", "svc=applied"}) {
		t.Fatalf("first = %v", got)
	}
	if got := outcomes(res.Second); !slices.Equal(got, []string{"pkg=satisfied", "svc=satisfied"}) {
		t.Fatalf("second = %v", got)
	}
	if !slices.Contains(g.h.ran, "apply svc.sh as root") || !slices.Contains(g.h.ran, "apply pkg.sh as syre") {
		t.Fatalf("users: %v", g.h.ran)
	}

	// A check that never sees what apply made fails on the first pass.
	res, _ = prove("print:installed")
	if res.State != protocol.ProofFailed || !strings.Contains(res.Error, "first pass") {
		t.Fatalf("broken check: %+v", res)
	}

	// No backend: unavailable, never a pass.
	res = Prove(context.Background(), func(context.Context, guest.Image) (guest.Disposable, error) { return nil, guest.ErrNoBackend },
		protocol.RunbookProve{ProofID: "p2", Image: "x", Steps: steps[:1], Scripts: []protocol.RunbookScript{script("pkg.sh", "make:pkg")}})
	if res.State != protocol.ProofUnavailable {
		t.Fatalf("no backend: %+v", res)
	}
	res = Prove(context.Background(), func(context.Context, guest.Image) (guest.Disposable, error) { return nil, errors.New("pull failed") },
		protocol.RunbookProve{ProofID: "p3", Image: "x", Steps: steps[:1], Scripts: []protocol.RunbookScript{script("pkg.sh", "make:pkg")}})
	if res.State != protocol.ProofError || !strings.Contains(res.Error, "pull failed") {
		t.Fatalf("pull failed: %+v", res)
	}
}

// A runbook whose check passes only after a second apply is applied on both passes: not
// idempotent.
func TestProveCatchesASecondApply(t *testing.T) {
	h := newFakeHost()
	g := &fakeGuest{h: h}
	n := 0
	steps := []protocol.RunbookStep{step("counter", "has:counter", "c.sh")}
	// Each apply "makes" the thing; the guest forgets it between passes, as a check that
	// looks at something the script does not leave behind would.
	res := Prove(context.Background(), func(context.Context, guest.Image) (guest.Disposable, error) { return forgetful{g, &n}, nil },
		protocol.RunbookProve{ProofID: "p", Image: "i", Steps: steps, Scripts: []protocol.RunbookScript{script("c.sh", "make:counter")}})
	if res.State != protocol.ProofFailed || !strings.Contains(res.Error, "not idempotent") {
		t.Fatalf("proof = %+v", res)
	}
}

// forgetful forgets what was made each time a pass starts (the os-release read).
type forgetful struct {
	*fakeGuest
	n *int
}

func (f forgetful) Exec(ctx context.Context, r guest.ExecRequest) guest.ExecResult {
	if len(r.Argv) == 3 && r.Argv[2] == "uname -m; cat /etc/os-release" {
		*f.n++
		f.h.mu.Lock()
		clear(f.h.has)
		f.h.mu.Unlock()
	}
	return f.fakeGuest.Exec(ctx, r)
}
