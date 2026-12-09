package deploy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/redact"
)

// fakeSystemd is the service manager as the applier drives it: systemctl --user,
// loginctl and journalctl, recorded. A unit is active once restarted, until disabled,
// unless down names it.
type fakeSystemd struct {
	mu      sync.Mutex
	calls   []string
	running map[string]bool
	down    map[string]string // unit → the state is-active reports instead
	linger  string            // "yes" or "no"
	// mayLinger: enable-linger succeeds.
	mayLinger bool
	noManager bool
	journal   string
	failVerb  map[string]error // systemctl verb → error
}

func newFakeSystemd() *fakeSystemd {
	return &fakeSystemd{running: map[string]bool{}, down: map[string]string{}, linger: "yes", failVerb: map[string]error{}}
}

func (f *fakeSystemd) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "systemctl":
		if f.noManager {
			return nil, errors.New("Failed to connect to bus: No medium found")
		}
		verb, unit := args[1], args[len(args)-1]
		if err := f.failVerb[verb]; err != nil {
			return nil, err
		}
		switch verb {
		case "restart":
			f.running[unit] = true
		case "disable":
			delete(f.running, unit)
		case "is-active":
			if s, ok := f.down[unit]; ok {
				return []byte(s + "\n"), errors.New("exit status 3")
			}
			if f.running[unit] {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), errors.New("exit status 3")
		}
		return nil, nil
	case "loginctl":
		switch args[0] {
		case "show-user":
			return []byte(f.linger + "\n"), nil
		case "enable-linger":
			if !f.mayLinger {
				return nil, errors.New("Could not enable linger: Access denied")
			}
			f.linger = "yes"
		}
		return nil, nil
	case "journalctl":
		return []byte(f.journal), nil
	}
	return nil, fmt.Errorf("unexpected command %s", name)
}

// count is how many calls start with prefix.
func (f *fakeSystemd) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeSystemd) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

// harness is an applier over a fake service manager, a fake hub (downloads) and a fake
// health endpoint.
type harness struct {
	t        *testing.T
	a        *Applier
	sd       *fakeSystemd
	root     string
	unitDir  string
	results  chan protocol.DeployResult
	statuses chan protocol.DeployStatus
	logs     *bytes.Buffer
	blobs    map[string][]byte
	gets     atomic.Int32
	// blockGets makes downloads wait for their context.
	blockGets atomic.Bool
	healthy   atomic.Bool
	health    *httptest.Server
	mu        sync.Mutex
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	linuxPaths(t)
	return newHarnessAnyOS(t)
}

// linuxPaths skips a test on Windows: the current link is a symlink renamed over the
// old one, which Windows refuses, and unit files hold Linux paths. Deploys run on Linux
// (the applier refuses elsewhere); the tests run on Linux and macOS.
func linuxPaths(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("deploy targets are Linux: Windows cannot rename a symlink over another")
	}
}

func newHarnessAnyOS(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, sd: newFakeSystemd(), root: filepath.Join(t.TempDir(), "deploys"), unitDir: filepath.Join(t.TempDir(), "units"),
		results: make(chan protocol.DeployResult, 16), statuses: make(chan protocol.DeployStatus, 64), logs: &bytes.Buffer{}, blobs: map[string][]byte{}}
	h.healthy.Store(true)
	h.health = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if h.healthy.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(h.health.Close)
	h.a = h.newApplier()
	return h
}

// newApplier is the applier after a syred restart: same directories, nothing in memory.
func (h *harness) newApplier() *Applier {
	a := NewApplier(Config{
		Root: h.root, UnitDir: h.unitDir, Runner: h.sd, NoHealthGrace: 10 * time.Millisecond,
		Download: h.download,
		Report:   func(r protocol.DeployResult) { h.results <- r },
		Status:   func(s protocol.DeployStatus) { h.statuses <- s },
		Logger:   slog.New(slog.NewTextHandler(lockedWriter{h}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	a.refusal = "" // the applier's logic is the same on every OS; the module refuses off Linux
	return a
}

type lockedWriter struct{ h *harness }

func (w lockedWriter) Write(p []byte) (int, error) {
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	return w.h.logs.Write(p)
}

func (h *harness) download(ctx context.Context, scope, digest, dst string) (int64, error) {
	h.gets.Add(1)
	if h.blockGets.Load() {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	h.mu.Lock()
	data, ok := h.blobs[digest]
	h.mu.Unlock()
	if !ok {
		return 0, errors.New("the hub refused: not a blob of this deploy")
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

const testSecret = "s3cr3t-db-pw-9a7c"

// release is a deploy.apply of release rel with one service, api, whose binary is bin
// and whose health check is the harness's endpoint.
func (h *harness) release(deployID, rel, bin string) protocol.DeployApply {
	data := []byte("\x7fELF " + bin)
	dg := string(blob.DigestOf(data))
	h.mu.Lock()
	h.blobs[dg] = data
	h.mu.Unlock()
	return protocol.DeployApply{
		DeployID: deployID, DeploySID: "dp" + deployID, Project: "Factory", Environment: "staging",
		ReleaseID: "id-" + rel, ReleaseSID: rel, ReleaseDir: rel,
		Services: []protocol.DeployService{{
			Name: "api", Kind: protocol.ServiceBinary, Repo: "api", SHA: "abc",
			Artifact:  protocol.DeployArtifact{Name: "api-linux-amd64", Digest: dg, Size: int64(len(data))},
			Run:       "{bin} serve --port 8080 --name '$NAME'",
			Health:    &protocol.DeployHealth{HTTP: h.health.URL + "/healthz", IntervalMS: 20, TimeoutMS: 500, StartGraceMS: 10},
			SecretSet: "api", Secrets: protocol.SecretValues{"DB_PASSWORD": testSecret, "QUOTED": `it's "x"`},
		}},
	}
}

func (h *harness) result() protocol.DeployResult {
	h.t.Helper()
	select {
	case r := <-h.results:
		return r
	case <-time.After(10 * time.Second):
		h.t.Fatal("no deploy.result")
	}
	return protocol.DeployResult{}
}

func (h *harness) noResult() {
	h.t.Helper()
	select {
	case r := <-h.results:
		h.t.Fatalf("an unexpected deploy.result %+v", r)
	default:
	}
}

func (h *harness) env() envDir {
	e, err := environmentDir(h.root, "Factory", "staging")
	if err != nil {
		h.t.Fatal(err)
	}
	return e
}

func (h *harness) current() string {
	h.t.Helper()
	target, err := os.Readlink(h.env().current())
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return filepath.Base(target)
}

func (h *harness) state() State {
	h.t.Helper()
	st, err := loadState(h.env())
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

// apply applies p and returns its result.
func (h *harness) apply(p protocol.DeployApply) protocol.DeployResult {
	h.t.Helper()
	h.a.Apply(context.Background(), p)
	return h.result()
}

func (h *harness) unit() string { return UnitName(h.env().project, "staging", "api") }

func TestApplyRunsTheReleaseBehindItsHealthGate(t *testing.T) {
	h := newHarness(t)
	res := h.apply(h.release("d1", "rl1", "v1"))
	if res.State != protocol.DeploySucceeded || res.Health != protocol.HealthPassed || res.RolledBack || res.Error != "" ||
		len(res.Services) != 1 || res.Services[0].Health != protocol.HealthPassed || res.FinishedAt.IsZero() {
		t.Fatalf("result %+v", res)
	}
	var states []protocol.DeployState
	for len(h.statuses) > 0 {
		states = append(states, (<-h.statuses).State)
	}
	if !slices.Contains(states, protocol.DeployApplying) || states[len(states)-1] != protocol.DeployHealthCheck {
		t.Fatalf("statuses %v", states)
	}
	if h.current() != "rl1" {
		t.Fatalf("current -> %q", h.current())
	}
	e := h.env()
	bin := filepath.Join(e.release("rl1"), "api", "api-linux-amd64")
	if data, err := os.ReadFile(bin); err != nil || string(data) != "\x7fELF v1" {
		t.Fatalf("artifact %q %v", data, err)
	}
	secrets := filepath.Join(e.release("rl1"), "api", secretsFile)
	raw, err := os.ReadFile(secrets)
	if err != nil || !strings.Contains(string(raw), "DB_PASSWORD='"+testSecret+"'\n") || !strings.Contains(string(raw), `QUOTED="it's \"x\""`) {
		t.Fatalf("secrets file %q %v", raw, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(secrets); fi.Mode().Perm() != 0o600 {
			t.Fatalf("secrets file mode %v", fi.Mode())
		}
		if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
			t.Fatalf("artifact mode %v", fi.Mode())
		}
	}
	unit, err := os.ReadFile(filepath.Join(h.unitDir, h.unit()))
	if err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(e.current(), "api")
	for _, want := range []string{
		"Slice=" + guard.DeploySlice + "\n",
		"WorkingDirectory=" + cur + "\n",
		"EnvironmentFile=" + filepath.Join(cur, secretsFile) + "\n",
		`ExecStart=/bin/sh -c "exec '` + filepath.Join(cur, "api-linux-amd64") + `' serve --port 8080 --name '$$NAME'"` + "\n",
		"Environment=SYRE_RELEASE=rl1 SYRE_SERVICE=api\n",
		"Restart=on-failure\n", "WantedBy=default.target\n",
	} {
		if !strings.Contains(string(unit), strings.ReplaceAll(want, `\`, `\\`)) && !strings.Contains(string(unit), want) {
			t.Fatalf("unit lacks %q:\n%s", want, unit)
		}
	}
	if !guard.IsDeployUnit(h.unit()) || !strings.HasPrefix(h.unit(), "syre-deploy-factory-") || !strings.HasSuffix(h.unit(), ".staging.api.service") {
		t.Fatalf("unit name %q", h.unit())
	}
	calls := h.sd.all()
	for _, want := range []string{"loginctl show-user", "systemctl --user daemon-reload", "systemctl --user enable " + h.unit(), "systemctl --user restart " + h.unit()} {
		if !strings.Contains(calls, want) {
			t.Fatalf("no %q in\n%s", want, calls)
		}
	}
	st := h.state()
	if st.Current != "rl1" || st.Previous != "" || st.Op != nil || st.Health != protocol.HealthPassed || len(st.Deploys) != 1 || st.Deploys[0].Before != "" {
		t.Fatalf("state %+v", st)
	}
	assertNoSecret(t, h)
}

// assertNoSecret checks the secret values are nowhere but the secrets files.
func assertNoSecret(t *testing.T, h *harness) {
	t.Helper()
	h.mu.Lock()
	logs := h.logs.String()
	h.mu.Unlock()
	if strings.Contains(logs, testSecret) {
		t.Fatalf("a secret in the log:\n%s", logs)
	}
	for _, dir := range []string{h.root, h.unitDir} {
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() == secretsFile || d.Type()&os.ModeSymlink != 0 {
				return err
			}
			raw, err := os.ReadFile(path)
			if err == nil && bytes.Contains(raw, []byte(testSecret)) && !strings.HasSuffix(path, "api-linux-amd64") {
				t.Fatalf("a secret in %s", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestHealthGateFailureRollsBackToThePreviousRelease(t *testing.T) {
	h := newHarness(t)
	if res := h.apply(h.release("d1", "rl1", "v1")); res.State != protocol.DeploySucceeded {
		t.Fatalf("first %+v", res)
	}
	h.healthy.Store(false)
	h.sd.journal = "starting v2\npanic: dial db: password " + testSecret + " rejected\nAuthorization: Bearer abcdefghijklmnop\n"
	restarts := h.sd.count("systemctl --user restart")
	res := h.apply(h.release("d2", "rl2", "v2"))
	if res.State != protocol.DeployRolledBack || !res.RolledBack || res.Health != protocol.HealthFailed ||
		!strings.Contains(res.Error, "api failed its health check") || !strings.Contains(res.Error, "answered 500") ||
		len(res.Services) != 1 || res.Services[0].Health != protocol.HealthFailed {
		t.Fatalf("result %+v", res)
	}
	if strings.Contains(res.LogTail, testSecret) || strings.Contains(res.LogTail, "abcdefghijklmnop") || !strings.Contains(res.LogTail, redact.Mark) ||
		!strings.Contains(res.LogTail, "panic: dial db") {
		t.Fatalf("log tail %q", res.LogTail)
	}
	if !strings.Contains(h.sd.all(), "journalctl --user -u "+h.unit()+" --since=@") {
		t.Fatalf("no journal read:\n%s", h.sd.all())
	}
	if h.current() != "rl1" {
		t.Fatalf("current -> %q after the rollback", h.current())
	}
	// Restarted on the new release, then on the old one.
	if n := h.sd.count("systemctl --user restart") - restarts; n != 2 {
		t.Fatalf("%d restarts", n)
	}
	st := h.state()
	if st.Current != "rl1" || st.Op != nil || st.Health != "" {
		t.Fatalf("state %+v", st)
	}
	if rec, _ := st.find("d2"); rec.Release != "rl2" || rec.Before != "rl1" || rec.State != protocol.DeployRolledBack {
		t.Fatalf("record %+v", rec)
	}
	unit, _ := os.ReadFile(filepath.Join(h.unitDir, h.unit()))
	if !strings.Contains(string(unit), "SYRE_RELEASE=rl1") {
		t.Fatalf("the unit is not rl1's again:\n%s", unit)
	}
	assertNoSecret(t, h)

	// The first release is still good: applying it again starts it and gates it.
	h.healthy.Store(true)
	if res := h.apply(h.release("d3", "rl1", "v1")); res.State != protocol.DeploySucceeded {
		t.Fatalf("re-apply %+v", res)
	}
}

// A unit that does not stay up fails the gate at once, whatever its health endpoint says.
func TestHealthGateFailsAServiceThatIsNotRunning(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	h.sd.mu.Lock()
	h.sd.down[h.unit()] = "activating"
	h.sd.mu.Unlock()
	res := h.apply(h.release("d2", "rl2", "v2"))
	if res.State != protocol.DeployRolledBack || !strings.Contains(res.Error, "api is not running (systemd: activating)") {
		t.Fatalf("result %+v", res)
	}
}

func TestFirstReleaseFailingItsGateIsStopped(t *testing.T) {
	h := newHarness(t)
	h.healthy.Store(false)
	res := h.apply(h.release("d1", "rl1", "v1"))
	if res.State != protocol.DeployFailed || res.Health != protocol.HealthFailed || !res.RolledBack {
		t.Fatalf("result %+v", res)
	}
	if !strings.Contains(h.sd.all(), "systemctl --user disable --now "+h.unit()) {
		t.Fatalf("not disabled:\n%s", h.sd.all())
	}
	if _, err := os.Stat(filepath.Join(h.unitDir, h.unit())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unit file is still there: %v", err)
	}
	if h.current() != "" {
		t.Fatalf("current -> %q", h.current())
	}
	if st := h.state(); st.Current != "" || len(st.Units) != 0 {
		t.Fatalf("state %+v", st)
	}
}

func TestStartFailureReturnsToThePreviousRelease(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	h.sd.mu.Lock()
	h.sd.failVerb["enable"] = errors.New("Failed to enable unit: bad setting")
	h.sd.mu.Unlock()
	res := h.apply(h.release("d2", "rl2", "v2"))
	if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "starting the release") || res.RolledBack {
		// enabling fails for the previous release too: it did not take.
		t.Fatalf("result %+v", res)
	}
	h.sd.mu.Lock()
	delete(h.sd.failVerb, "enable")
	h.sd.mu.Unlock()
	if h.current() != "rl1" {
		t.Fatalf("current -> %q", h.current())
	}
}

func TestFetchFailureChangesNothing(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	restarts := h.sd.count("systemctl --user restart")
	p := h.release("d2", "rl2", "v2")
	p.Services[0].Artifact.Digest = string(blob.DigestOf([]byte("not on the hub")))
	res := h.apply(p)
	if res.State != protocol.DeployFailed || res.RolledBack || !strings.Contains(res.Error, "fetching api-linux-amd64") {
		t.Fatalf("result %+v", res)
	}
	if h.current() != "rl1" || h.sd.count("systemctl --user restart") != restarts {
		t.Fatalf("something changed: current %q\n%s", h.current(), h.sd.all())
	}
}

func TestRollbackRequestReturnsToTheReleaseBefore(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	h.apply(h.release("d2", "rl2", "v2"))
	if h.current() != "rl2" || h.state().Previous != "rl1" {
		t.Fatalf("current %q state %+v", h.current(), h.state())
	}
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "d2", Reason: "another target failed"})
	res := h.result()
	if res.State != protocol.DeployRolledBack || !res.RolledBack || res.Error != "" {
		t.Fatalf("rollback %+v", res)
	}
	if h.current() != "rl1" {
		t.Fatalf("current -> %q", h.current())
	}
	if st := h.state(); st.Previous != "rl2" || st.Op != nil {
		t.Fatalf("state %+v", st)
	}
	// Again (the hub asks on every relink until it has the answer): nothing restarts.
	restarts := h.sd.count("systemctl --user restart")
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "d2"})
	if res := h.result(); res.State != protocol.DeployRolledBack || !res.RolledBack {
		t.Fatalf("second rollback %+v", res)
	}
	if h.sd.count("systemctl --user restart") != restarts {
		t.Fatal("a repeated rollback restarted the services")
	}
	// The first deploy rolls back to nothing: its services stop.
	h.apply(h.release("d3", "rl2", "v2"))
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "d1"})
	if res := h.result(); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "runs release rl2 now") {
		t.Fatalf("rollback of an old deploy %+v", res)
	}
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "nope"})
	if res := h.result(); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "no record") {
		t.Fatalf("unknown deploy %+v", res)
	}
}

func TestFirstReleaseRollsBackToNothing(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "d1"})
	if res := h.result(); res.State != protocol.DeployRolledBack || !res.RolledBack {
		t.Fatalf("rollback %+v", res)
	}
	if h.current() != "" || !strings.Contains(h.sd.all(), "systemctl --user disable --now "+h.unit()) {
		t.Fatalf("current %q\n%s", h.current(), h.sd.all())
	}
}

func TestReapplyingTheRunningReleaseIsANoOp(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	gets, restarts := h.gets.Load(), h.sd.count("systemctl --user restart")
	res := h.apply(h.release("d2", "rl1", "v1"))
	if res.State != protocol.DeploySucceeded || res.Health != protocol.HealthPassed || len(res.Services) != 1 {
		t.Fatalf("result %+v", res)
	}
	if h.gets.Load() != gets || h.sd.count("systemctl --user restart") != restarts {
		t.Fatalf("a no-op apply fetched or restarted:\n%s", h.sd.all())
	}
	// Its unit went down since: applying it again restarts and gates it, fetching nothing.
	h.sd.mu.Lock()
	delete(h.sd.running, h.unit())
	h.sd.mu.Unlock()
	if res := h.apply(h.release("d3", "rl1", "v1")); res.State != protocol.DeploySucceeded {
		t.Fatalf("result %+v", res)
	}
	if h.gets.Load() != gets || h.sd.count("systemctl --user restart") != restarts+1 {
		t.Fatalf("gets %d, restarts %d", h.gets.Load()-gets, h.sd.count("systemctl --user restart")-restarts)
	}
	// Its secrets changed: they are written and the service restarted to read them.
	p := h.release("d4", "rl1", "v1")
	p.Services[0].Secrets = protocol.SecretValues{"DB_PASSWORD": "rotated-pw-1234"}
	if res := h.apply(p); res.State != protocol.DeploySucceeded {
		t.Fatalf("result %+v", res)
	}
	if h.sd.count("systemctl --user restart") != restarts+2 {
		t.Fatalf("changed secrets did not restart the service:\n%s", h.sd.all())
	}
	raw, err := os.ReadFile(filepath.Join(h.env().release("rl1"), "api", secretsFile))
	if err != nil || !strings.Contains(string(raw), "rotated-pw-1234") {
		t.Fatalf("secrets file %q, %v", raw, err)
	}
}

// The release sid goes into a unit file line: a new line in it would add directives.
func TestValidateApplyRefusesAnUnsafeReleaseSID(t *testing.T) {
	p := protocol.DeployApply{DeployID: "d1", Project: "Factory", Environment: "staging", ReleaseDir: "rl1",
		Services: []protocol.DeployService{{Name: "api", Kind: protocol.ServiceCompose}}}
	for _, sid := range []string{"", "rl1\nExecStartPre=/bin/sh -c evil", "rl 1", "rl%n"} {
		p.ReleaseSID = sid
		if _, err := validateApply(t.TempDir(), p); err == nil || !strings.Contains(err.Error(), "release sid") {
			t.Errorf("sid %q: %v", sid, err)
		}
	}
}

func TestSecretsLaidOut(t *testing.T) {
	e := envDir{dir: t.TempDir()}
	p := protocol.DeployApply{ReleaseDir: "rl1", Services: []protocol.DeployService{
		{Name: "api", SecretSet: "api", Secrets: protocol.SecretValues{"K": "v1"}},
		{Name: "web"},
	}}
	for _, sv := range p.Services {
		if err := os.MkdirAll(filepath.Join(e.release("rl1"), sv.Name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if secretsLaidOut(e, p) {
		t.Fatal("api has no secrets file yet")
	}
	if err := writeSecrets(filepath.Join(e.release("rl1"), "api"), p.Services[0].Secrets); err != nil {
		t.Fatal(err)
	}
	if !secretsLaidOut(e, p) {
		t.Fatal("the laid-out secrets do not match")
	}
	p.Services[0].Secrets = protocol.SecretValues{"K": "v2"}
	if secretsLaidOut(e, p) {
		t.Fatal("changed secrets match")
	}
	p.Services[0].Secrets = protocol.SecretValues{"K": "v1"}
	if err := writeSecrets(filepath.Join(e.release("rl1"), "web"), protocol.SecretValues{"X": "y"}); err != nil {
		t.Fatal(err)
	}
	if secretsLaidOut(e, p) {
		t.Fatal("web gives no secrets but has a secrets file")
	}
}

// syred stops during the health gate: the next syred puts the previous release back and
// reports the deploy failed; while it does, the deploy is listed as active.
func TestRecoverAfterAStopDuringTheGate(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	ctx, cancel := context.WithCancel(context.Background())
	p := h.release("d2", "rl2", "v2")
	p.Services[0].Health.StartGraceMS = 60_000
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.a.Apply(ctx, p)
	}()
	for s := range h.statuses {
		if s.State == protocol.DeployHealthCheck {
			break
		}
	}
	cancel()
	<-done
	h.noResult()
	if st := h.state(); st.Op == nil || st.Op.Phase != PhaseGating || st.Current != "rl2" {
		t.Fatalf("state after the stop %+v", st)
	}
	a2 := h.newApplier()
	if ids := a2.Interrupted(); !slices.Equal(ids, []string{"d2"}) {
		t.Fatalf("interrupted %v", ids)
	}
	a2.Recover(context.Background())
	res := h.result()
	if res.DeployID != "d2" || res.State != protocol.DeployFailed || !res.RolledBack || !strings.Contains(res.Error, "syred stopped while applying") {
		t.Fatalf("recovered %+v", res)
	}
	if h.current() != "rl1" || h.state().Op != nil {
		t.Fatalf("current %q state %+v", h.current(), h.state())
	}
	// Nothing left to do.
	if ids := a2.Interrupted(); len(ids) != 0 {
		t.Fatalf("still interrupted %v", ids)
	}
	a2.Recover(context.Background())
	h.noResult()
}

// syred stops while fetching: nothing changed, and the next apply of the environment
// reports it before it starts.
func TestAStopWhileFetchingIsRepairedByTheNextApply(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	restarts := h.sd.count("systemctl --user restart")
	h.blockGets.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.a.Apply(ctx, h.release("d2", "rl2", "v2"))
	}()
	waitUntil(t, func() bool { return h.gets.Load() > 1 })
	cancel()
	<-done
	h.noResult()
	if st := h.state(); st.Op == nil || st.Op.Phase != PhaseFetching {
		t.Fatalf("state %+v", st)
	}
	h.blockGets.Store(false)
	a2 := h.newApplier()
	a2.Apply(context.Background(), h.release("d3", "rl3", "v3"))
	first, second := h.result(), h.result()
	if first.DeployID != "d2" || first.State != protocol.DeployFailed || first.RolledBack || !strings.Contains(first.Error, "nothing changed") {
		t.Fatalf("repaired %+v", first)
	}
	if second.DeployID != "d3" || second.State != protocol.DeploySucceeded {
		t.Fatalf("next apply %+v", second)
	}
	if h.sd.count("systemctl --user restart") != restarts+1 || h.current() != "rl3" {
		t.Fatalf("restarts %d, current %q", h.sd.count("systemctl --user restart")-restarts, h.current())
	}
}

// syred stopped after deciding an outcome and before it was sent: it is sent again.
func TestRecoverResendsADecidedOutcome(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	st := h.state()
	st.Op = &Op{Kind: OpApply, DeployID: "d1", Release: "rl1", Phase: PhaseDone,
		Result: &protocol.DeployResult{DeployID: "d1", State: protocol.DeploySucceeded, Health: protocol.HealthPassed}}
	if err := saveState(h.env(), st); err != nil {
		t.Fatal(err)
	}
	restarts := h.sd.count("systemctl --user restart")
	h.newApplier().Recover(context.Background())
	if res := h.result(); res.DeployID != "d1" || res.State != protocol.DeploySucceeded {
		t.Fatalf("resent %+v", res)
	}
	if h.sd.count("systemctl --user restart") != restarts || h.state().Op != nil {
		t.Fatal("resending restarted something or kept the operation")
	}
}

func TestApplyRefusals(t *testing.T) {
	t.Run("lingering off", func(t *testing.T) {
		h := newHarness(t)
		h.sd.linger = "no"
		res := h.apply(h.release("d1", "rl1", "v1"))
		if res.State != protocol.DeployFailed || !strings.Contains(res.Error, "lingering is off for") ||
			!strings.Contains(res.Error, "sudo loginctl enable-linger") || h.gets.Load() != 0 {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("lingering enabled", func(t *testing.T) {
		h := newHarness(t)
		h.sd.linger, h.sd.mayLinger = "no", true
		if res := h.apply(h.release("d1", "rl1", "v1")); res.State != protocol.DeploySucceeded {
			t.Fatalf("result %+v", res)
		}
		if !strings.Contains(h.sd.all(), "loginctl enable-linger") {
			t.Fatal("lingering was not enabled")
		}
	})
	t.Run("no user manager", func(t *testing.T) {
		h := newHarness(t)
		h.sd.noManager = true
		if res := h.apply(h.release("d1", "rl1", "v1")); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "no systemd user manager") {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("not linux", func(t *testing.T) {
		h := newHarness(t)
		h.a.refusal = "syred applies deploys on Linux machines only (systemd user units); this machine runs plan9"
		if res := h.apply(h.release("d1", "rl1", "v1")); res.State != protocol.DeployFailed || !strings.Contains(res.Error, "Linux machines only") {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		h := newHarness(t)
		for name, mutate := range map[string]func(*protocol.DeployApply){
			"release dir": func(p *protocol.DeployApply) { p.ReleaseDir = "../x" },
			"environment": func(p *protocol.DeployApply) { p.Environment = "Prod.1" },
			"compose":     func(p *protocol.DeployApply) { p.Services[0].Kind = protocol.ServiceCompose },
			"artifact":    func(p *protocol.DeployApply) { p.Services[0].Artifact.Name = "../api" },
			"run":         func(p *protocol.DeployApply) { p.Services[0].Run = "/usr/bin/api" },
			"secret key":  func(p *protocol.DeployApply) { p.Services[0].Secrets = protocol.SecretValues{"A-B": testSecret} },
		} {
			p := h.release("d1", "rl1", "v1")
			mutate(&p)
			if res := h.apply(p); res.State != protocol.DeployFailed || strings.Contains(res.Error, testSecret) {
				t.Fatalf("%s: %+v", name, res)
			}
		}
		if h.gets.Load() != 0 || h.sd.count("systemctl") != 0 {
			t.Fatal("an invalid apply touched something")
		}
	})
}

func TestPruneKeepsTheCurrentAndPreviousReleases(t *testing.T) {
	h := newHarness(t)
	for i := 1; i <= 6; i++ {
		rel := fmt.Sprintf("rl%d", i)
		if res := h.apply(h.release(fmt.Sprintf("d%d", i), rel, rel)); res.State != protocol.DeploySucceeded {
			t.Fatalf("%s: %+v", rel, res)
		}
		// Distinct modification times, as releases days apart have.
		at := time.Now().Add(time.Duration(i-10) * time.Hour)
		if err := os.Chtimes(h.env().release(rel), at, at); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(h.env().dir, releasesDir))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"rl4", "rl5", "rl6"}) {
		t.Fatalf("releases kept %v", names)
	}
	// Rolling back the last deploy finds its release.
	h.a.Rollback(context.Background(), protocol.DeployRollback{DeployID: "d6"})
	if res := h.result(); res.State != protocol.DeployRolledBack || h.current() != "rl5" {
		t.Fatalf("rollback %+v, current %q", res, h.current())
	}
}

func TestStateAndManifestHoldNoSecretValues(t *testing.T) {
	h := newHarness(t)
	h.apply(h.release("d1", "rl1", "v1"))
	m, err := readManifest(h.env(), "rl1")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Services) != 1 || m.Services[0].Secrets != nil || m.Services[0].SecretSet != "api" || m.Services[0].Health == nil {
		t.Fatalf("manifest %+v", m)
	}
	raw, _ := json.Marshal(h.state())
	if bytes.Contains(raw, []byte(testSecret)) {
		t.Fatalf("state %s", raw)
	}
	assertNoSecret(t, h)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A deploy of the current release can be rolled back to the release it replaced even
// when the current release was deployed again since, so pruning keeps that release.
func TestPruneKeepsWhatARollbackReturnsTo(t *testing.T) {
	e := envDir{dir: t.TempDir()}
	at := time.Now().Add(-time.Hour)
	for i := 1; i <= 5; i++ {
		dir := e.release(fmt.Sprintf("rl%d", i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Minute)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	st := State{Current: "rl5", Previous: "rl4", Deploys: []Record{
		{DeployID: "d1", Release: "rl5", Before: "rl1", State: protocol.DeploySucceeded},
		{DeployID: "d2", Release: "rl4", Before: "rl5", State: protocol.DeploySucceeded},
		{DeployID: "d3", Release: "rl5", Before: "rl4", State: protocol.DeploySucceeded},
	}}
	if _, _, err := prune(e, st); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{"rl1": true, "rl2": false, "rl3": false, "rl4": true, "rl5": true} {
		if _, err := os.Stat(e.release(rel)); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", rel, err == nil, want)
		}
	}
}
