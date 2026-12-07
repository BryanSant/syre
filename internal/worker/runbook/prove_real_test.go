package runbook

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
)

// realGuests returns this machine's provisioners when a real-guest test is asked for:
// SYRE_TEST_PODMAN=1 (Podman, Linux or macOS) or SYRE_TEST_WSL_GUEST=1 (WSL, Windows).
// SYRE_TEST_GUEST_CACHE keeps the WSL cache between runs.
func realGuests(t *testing.T) Guests {
	t.Helper()
	if testing.Short() {
		t.Skip("makes a real guest")
	}
	cache := os.Getenv("SYRE_TEST_GUEST_CACHE")
	if cache == "" {
		cache = t.TempDir()
	}
	var ps []guest.Provisioner
	for _, p := range guest.Provisioners(guest.ProvisionerConfig{CacheDir: cache}) {
		switch p.Kind() {
		case guest.KindWSL:
			if runtime.GOOS == "windows" && os.Getenv("SYRE_TEST_WSL_GUEST") == "1" {
				ps = append(ps, p)
			}
		case guest.KindPodman:
			if os.Getenv("SYRE_TEST_PODMAN") == "1" {
				ps = append(ps, p)
			}
		case guest.KindDocker, guest.KindAppleContainer, guest.KindLima, guest.KindOrbStack, guest.KindPodmanMachine:
		}
	}
	if len(ps) == 0 || !ps[0].Available(context.Background()) {
		t.Skip("set SYRE_TEST_PODMAN=1 (with podman) or SYRE_TEST_WSL_GUEST=1 (Windows) to prove on a real guest")
	}
	return func(ctx context.Context, img guest.Image) (guest.Disposable, error) {
		return guest.NewDisposable(ctx, ps, img)
	}
}

// TestProveOnARealGuest proves a small runbook on a fresh Ubuntu 24.04 guest: a step as
// the guest's user, one as root that installs a package and starts a unit, then a second
// pass that finds both satisfied. A runbook whose check never sees what it made fails.
func TestProveOnARealGuest(t *testing.T) {
	guests := realGuests(t)
	steps := []protocol.RunbookStep{
		{Kind: protocol.RunbookStepScript, Name: "home", Check: "test -f $HOME/.syre-proof", Apply: "host/home.sh", TimeoutMS: 60_000},
		{Kind: protocol.RunbookStepScript, Name: "nginx", Check: "systemctl is-active --quiet nginx", Apply: "host/nginx.sh", Privileged: true, TimeoutMS: 600_000},
	}
	scripts := []protocol.RunbookScript{
		script("host/home.sh", "set -e\ntest \"$(id -u)\" != 0\ntouch \"$HOME/.syre-proof\"\necho \"made for $"+EnvUser+"\"\n"),
		script("host/nginx.sh", "set -e\nexport DEBIAN_FRONTEND=noninteractive\napt-get update -qq\napt-get install -y -qq --no-install-recommends nginx >/dev/null\nsystemctl enable --now nginx\n"),
	}
	start := time.Now()
	res := Prove(context.Background(), guests, protocol.RunbookProve{ProofID: "p", Image: "docker.io/library/ubuntu:24.04", Steps: steps, Scripts: scripts})
	t.Logf("proof %s on %s in %s: %s", res.State, res.Backend, time.Since(start).Round(time.Second), res.Error)
	if res.State != protocol.ProofPassed {
		for _, s := range append(res.First, res.Second...) {
			t.Logf("%s %s %s\n%s", s.Name, s.Outcome, s.Note, s.Tail)
		}
		t.Fatalf("proof = %s: %s", res.State, res.Error)
	}
	if res.First[0].Outcome != protocol.RunbookStepApplied || res.First[1].Outcome != protocol.RunbookStepApplied ||
		res.Second[0].Outcome != protocol.RunbookStepSatisfied || res.Second[1].Outcome != protocol.RunbookStepSatisfied {
		t.Fatalf("passes = %v / %v", outcomes(res.First), outcomes(res.Second))
	}
	if !strings.Contains(res.First[0].Tail, "made for "+guest.DisposableUser) {
		t.Fatalf("home tail = %q", res.First[0].Tail)
	}

	broken := []protocol.RunbookStep{{Kind: protocol.RunbookStepScript, Name: "never", Check: "test -f /nonexistent", Apply: "host/home.sh", TimeoutMS: 60_000}}
	res = Prove(context.Background(), guests, protocol.RunbookProve{ProofID: "p2", Image: "docker.io/library/ubuntu:24.04", Steps: broken, Scripts: scripts[:1]})
	if res.State != protocol.ProofFailed || !strings.Contains(res.Error, "the check still fails") {
		t.Fatalf("broken runbook proof = %+v", res)
	}
}

// TestProveTheExampleVPSRunbook proves docs/examples/runbook-vps (Caddy, PostgreSQL, ufw,
// lingering) on a fresh guest of SYRE_TEST_RUNBOOK_IMAGE (default Ubuntu 24.04).
// SYRE_TEST_RUNBOOK_EXAMPLE=1 asks for it (it installs packages from the network).
func TestProveTheExampleVPSRunbook(t *testing.T) {
	if os.Getenv("SYRE_TEST_RUNBOOK_EXAMPLE") != "1" {
		t.Skip("set SYRE_TEST_RUNBOOK_EXAMPLE=1 (with a real guest backend) to prove the example runbook")
	}
	guests := realGuests(t)
	root := filepath.Join("..", "..", "..", "docs", "examples", "runbook-vps")
	host, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(spec.Path)))
	if err != nil {
		t.Fatal(err)
	}
	rb, err := spec.Parse(host)
	if err != nil {
		t.Fatal(err)
	}
	var steps []protocol.RunbookStep
	for _, s := range rb.Steps {
		steps = append(steps, protocol.RunbookStep{Kind: protocol.RunbookStepScript, Name: s.Name, Check: s.Check, Apply: s.Apply, Privileged: s.Privileged,
			TimeoutMS: s.Timeout.Milliseconds(), Requires: protocol.RunbookRequires{OS: s.Requires.OS, Arch: s.Requires.Arch,
				Distro: s.Requires.Distro, Version: s.Requires.Version}})
	}
	var scripts []protocol.RunbookScript
	err = filepath.WalkDir(filepath.Join(root, ".syre", "host"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p) // under root by construction
		scripts = append(scripts, script(filepath.ToSlash(rel), strings.ReplaceAll(string(b), "\r\n", "\n")))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	image := os.Getenv("SYRE_TEST_RUNBOOK_IMAGE")
	if image == "" {
		image = "docker.io/library/ubuntu:24.04"
	}
	start := time.Now()
	res := Prove(context.Background(), guests, protocol.RunbookProve{ProofID: "example", Image: image, Steps: steps, Scripts: scripts})
	t.Logf("proof %s on %s (%s) in %s: %s", res.State, res.Backend, image, time.Since(start).Round(time.Second), res.Error)
	for i, s := range res.First {
		second := protocol.RunbookStepOutcome("-")
		if i < len(res.Second) {
			second = res.Second[i].Outcome
		}
		t.Logf("%-10s first %-9s second %-9s %s", s.Name, s.Outcome, second, s.Note)
		if s.Outcome == protocol.RunbookStepFailed {
			t.Logf("tail:\n%s", s.Tail)
		}
	}
	if res.State != protocol.ProofPassed {
		t.Fatalf("proof = %s: %s", res.State, res.Error)
	}
}
