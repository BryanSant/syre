package worker

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/agentpin"
)

// fakeAgentUpdate stubs every outside effect of runAgentUpdate, so no test ever runs a
// real installer or a real agent CLI: the binary lookup, the process table, the probes
// (which read the fixture binary's content: "<version>", or "broken <version>" for a
// release whose --help fails) and the update command (upgrade, which changes the
// fixture the way the agent's updater would). The snapshot and the rollback are real,
// on fixture files under a temp home, and it captures what the daemon sends.
type fakeAgentUpdate struct {
	t       *testing.T
	d       *Daemon
	home    string
	bin     string
	procs   int
	cmds    []AgentCommand
	upgrade func(c AgentCommand) error
	probe   func(args []string) ([]byte, error) // overrides reading the fixture
}

func newFakeAgentUpdate(t *testing.T) *fakeAgentUpdate {
	t.Helper()
	// The home is reached through a directory link, so resolved paths differ from the
	// ones under home, as on a Windows runner whose home is an 8.3 short path.
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(t.TempDir(), home); err != nil {
		t.Fatal(err)
	}
	f := &fakeAgentUpdate{t: t, d: &Daemon{logger: discardLogger()}, home: home}
	f.d.queues = newConnQueues()
	oldFind, oldProbe, oldProcs, oldRun, oldRoot, oldRoots := findAgentBinary, runAgentProbe, agentProcessCount, runAgentUpgradeCmd, agentLKGRoot, lkgRoots
	t.Cleanup(func() {
		findAgentBinary, runAgentProbe, agentProcessCount, runAgentUpgradeCmd, agentLKGRoot, lkgRoots = oldFind, oldProbe, oldProcs, oldRun, oldRoot, oldRoots
		agentpin.Set(nil)
	})
	agentpin.Set(nil)
	findAgentBinary = func(string) (string, bool) { return f.bin, f.bin != "" }
	runAgentProbe = func(_ context.Context, _ protocol.AgentCLI, bin string, args ...string) ([]byte, error) {
		if f.probe != nil {
			return f.probe(args)
		}
		raw, err := os.ReadFile(bin)
		if err != nil {
			return nil, err
		}
		content := strings.TrimSpace(string(raw))
		ver, broken := strings.CutPrefix(content, "broken ")
		if broken && slices.Contains(args, "--help") {
			return []byte("SyntaxError: Unexpected token"), errors.New("exit status 1")
		}
		return []byte(ver + " (fixture)"), nil
	}
	agentProcessCount = func(string) int { return f.procs }
	runAgentUpgradeCmd = func(_ context.Context, c AgentCommand) ([]byte, error) {
		f.cmds = append(f.cmds, c)
		if f.upgrade == nil {
			return nil, nil
		}
		return nil, f.upgrade(c)
	}
	agentLKGRoot = func() string { return filepath.Join(home, ".syre", "agent-lkg") }
	lkgRoots = func() []string { return []string{home} }
	return f
}

// path is a fixture path under the fake home.
func (f *fakeAgentUpdate) path(parts ...string) string {
	return filepath.Join(append([]string{f.home}, parts...)...)
}

func (f *fakeAgentUpdate) write(p, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeAgentUpdate) read(p string) string {
	f.t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// symlink makes link -> target, skipping the test where the OS won't (Windows without
// developer mode).
func (f *fakeAgentUpdate) symlink(target, link string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		f.t.Fatal(err)
	}
	_ = os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		f.t.Skipf("symlinks unavailable: %v", err)
	}
}

// claudeLayout is claude's native install: ~/.local/bin/claude -> versions/<v>, a file.
func (f *fakeAgentUpdate) claudeLayout(ver string) {
	f.write(f.path(".local", "share", "claude", "versions", ver), ver)
	f.symlink(f.path(".local", "share", "claude", "versions", ver), f.path(".local", "bin", "claude"))
	f.bin = f.path(".local", "bin", "claude")
}

// claudeUpdatesTo is claude's updater: a new versions/<v>, the link moved to it, and the
// old version pruned (its pruning keeps the two newest; here it takes the old one).
func (f *fakeAgentUpdate) claudeUpdatesTo(content, ver, old string) func(AgentCommand) error {
	return func(AgentCommand) error {
		f.write(f.path(".local", "share", "claude", "versions", ver), content)
		f.symlink(f.path(".local", "share", "claude", "versions", ver), f.path(".local", "bin", "claude"))
		return os.Remove(f.path(".local", "share", "claude", "versions", old))
	}
}

// statuses drains the agent update statuses the daemon sent.
func (f *fakeAgentUpdate) statuses() []protocol.WorkerAgentUpdateStatus {
	f.t.Helper()
	var out []protocol.WorkerAgentUpdateStatus
	for {
		msg, ok := f.d.queues.popControl()
		if !ok {
			return out
		}
		var env protocol.Envelope
		if err := json.Unmarshal(msg.data, &env); err != nil {
			f.t.Fatal(err)
		}
		if env.Type != protocol.MsgWorkerAgentUpdateStatus {
			continue
		}
		st, err := protocol.DecodePayload[protocol.WorkerAgentUpdateStatus](env)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, st)
	}
}

func states(sts []protocol.WorkerAgentUpdateStatus) []protocol.AgentUpdateState {
	out := make([]protocol.AgentUpdateState, len(sts))
	for i, s := range sts {
		out[i] = s.State
	}
	return out
}

func lastState(sts []protocol.WorkerAgentUpdateStatus) protocol.AgentUpdateState {
	if len(sts) == 0 {
		return ""
	}
	return sts[len(sts)-1].State
}

// lkgDirs lists what the LKG root holds: one directory per agent, nothing else.
func (f *fakeAgentUpdate) lkgDirs() []string {
	f.t.Helper()
	ents, err := os.ReadDir(agentLKGRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// TestAgentUpdateWaitsWhileTheAgentRuns: with a process of the agent running (a user's
// terminal session or a Syre chat), the update changes nothing and reports busy.
func TestAgentUpdateWaitsWhileTheAgentRuns(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.write(f.path(".local", "bin", "kiro-cli"), "3.9.0")
	f.bin = f.path(".local", "bin", "kiro-cli")
	f.procs = 1
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIKiro})
	if len(f.cmds) != 0 {
		t.Fatalf("the upgrade ran while kiro was running: %+v", f.cmds)
	}
	if got := states(f.statuses()); !slices.Equal(got, []protocol.AgentUpdateState{protocol.AgentUpdateChecking, protocol.AgentUpdateBusy}) {
		t.Fatalf("states = %v, want checking, busy", got)
	}

	f.procs = 0
	f.upgrade = func(AgentCommand) error {
		f.write(f.bin, "3.10.0")
		return nil
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIKiro})
	if len(f.cmds) != 1 || !slices.Equal(f.cmds[0].Args, []string{"update"}) {
		t.Fatalf("commands once idle = %+v, want kiro-cli update", f.cmds)
	}
	sts := f.statuses()
	if got := states(sts); !slices.Equal(got, []protocol.AgentUpdateState{protocol.AgentUpdateChecking, protocol.AgentUpdateUpdating, protocol.AgentUpdateUpdated}) {
		t.Fatalf("states once idle = %v", got)
	}
	if last := sts[len(sts)-1]; last.OldVersion != "3.9.0" || last.NewVersion != "3.10.0" {
		t.Fatalf("versions = %+v", last)
	}
	// A healthy update drops the LKG: versions never stack up.
	if got := f.lkgDirs(); len(got) != 0 {
		t.Fatalf("LKG root after a healthy update = %v, want empty", got)
	}
}

// TestAgentUpdateRefusedWithoutAgentDiscovery: a daemon that runs none of the host's
// agent CLIs (tests, the e2e suite) answers unsupported and runs no installer.
func TestAgentUpdateRefusedWithoutAgentDiscovery(t *testing.T) {
	t.Setenv(DisableAgentDiscoveryEnv, "1")
	f := newFakeAgentUpdate(t)
	f.claudeLayout("2.1.0")
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude})
	if len(f.cmds) != 0 {
		t.Fatalf("the upgrade ran with agent discovery disabled: %+v", f.cmds)
	}
	if got := lastState(f.statuses()); got != protocol.AgentUpdateUnsupported {
		t.Fatalf("state = %q, want unsupported", got)
	}
}

// TestAgentUpdateRollsBackALinkedRelease: claude's new version fails its health check
// (its --help fails), and its updater pruned the old version file. Syre puts the old file
// back from the LKG, points the link at it again, pins claude locally and reports
// rolled_back with the restored version.
func TestAgentUpdateRollsBackALinkedRelease(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.claudeLayout("2.1.0")
	f.upgrade = f.claudeUpdatesTo("broken 2.2.0", "2.2.0", "2.1.0")
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude})

	sts := f.statuses()
	if got := states(sts); !slices.Equal(got, []protocol.AgentUpdateState{protocol.AgentUpdateChecking, protocol.AgentUpdateUpdating, protocol.AgentUpdateRolledBack}) {
		t.Fatalf("states = %v (%+v)", got, sts)
	}
	last := sts[len(sts)-1]
	if last.OldVersion != "2.1.0" || last.NewVersion != "2.2.0" || !strings.Contains(last.Error, "--help") {
		t.Fatalf("rolled_back = %+v", last)
	}
	if target, err := os.Readlink(f.bin); err != nil || target != f.path(".local", "share", "claude", "versions", "2.1.0") {
		t.Fatalf("claude link = %q %v, want versions/2.1.0", target, err)
	}
	if got := f.read(f.bin); got != "2.1.0" {
		t.Fatalf("claude runs %q, want 2.1.0", got)
	}
	// The agent's own other version (the bad one) is left where its updater put it.
	if got := f.read(f.path(".local", "share", "claude", "versions", "2.2.0")); got != "broken 2.2.0" {
		t.Fatalf("versions/2.2.0 = %q", got)
	}
	if v, ok := agentpin.Pin("claude"); !ok || v != "2.1.0" {
		t.Fatalf("local pin = %q %v, want 2.1.0", v, ok)
	}
	// Exactly one LKG is kept, for claude.
	if got := f.lkgDirs(); !slices.Equal(got, []string{"claude"}) {
		t.Fatalf("LKG root = %v, want [claude]", got)
	}
}

// TestAgentUpdateSlowInstallerStillRollsBack: an installer that takes longer than a
// step's deadline leaves the health check and the rollback a live context, so a broken
// release is still found broken and rolled back (not failed on an expired deadline).
func TestAgentUpdateSlowInstallerStillRollsBack(t *testing.T) {
	f := newFakeAgentUpdate(t)
	old := agentUpdateTimeout
	agentUpdateTimeout = 100 * time.Millisecond
	t.Cleanup(func() { agentUpdateTimeout = old })
	probe := runAgentProbe
	runAgentProbe = func(ctx context.Context, a protocol.AgentCLI, bin string, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return probe(ctx, a, bin, args...)
	}
	f.claudeLayout("2.1.0")
	updates := f.claudeUpdatesTo("broken 2.2.0", "2.2.0", "2.1.0")
	f.upgrade = func(c AgentCommand) error {
		time.Sleep(2 * agentUpdateTimeout)
		return updates(c)
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude})

	sts := f.statuses()
	if last := sts[len(sts)-1]; last.State != protocol.AgentUpdateRolledBack || last.OldVersion != "2.1.0" {
		t.Fatalf("last = %+v, want rolled_back to 2.1.0", last)
	}
}

// TestAgentUpdateRollsBackAReleaseDirectory: codex's updater adds releases/<v>, moves
// current to it and prunes the old release; the rollback restores the release directory
// and current, and keeps selection-history.
func TestAgentUpdateRollsBackAReleaseDirectory(t *testing.T) {
	f := newFakeAgentUpdate(t)
	standalone := f.path(".codex", "packages", "standalone")
	release := func(v string) string { return filepath.Join(standalone, "releases", v+"-x86_64-unknown-linux-musl") }
	f.write(filepath.Join(release("0.171.0"), "bin", "codex"), "0.171.0")
	f.write(filepath.Join(release("0.171.0"), "codex-resources", "a.txt"), "resource")
	f.write(filepath.Join(standalone, "selection-history"), "0.171.0\n0.170.0\n")
	f.symlink(release("0.171.0"), filepath.Join(standalone, "current"))
	f.symlink(filepath.Join(standalone, "current", "bin", "codex"), f.path(".local", "bin", "codex"))
	f.bin = f.path(".local", "bin", "codex")
	if runtime.GOOS == "windows" {
		// Its links are junctions there: it rolls back by installing the version again.
		plan, reason := DetectAgentUpgrade(protocol.AgentCLICodex, f.bin, f.bin)
		if _, ok := plan.lkg.(lkgReinstall); !ok || reason != "" {
			t.Fatalf("codex on Windows keeps its LKG by %T (%s), want a reinstall", plan.lkg, reason)
		}
		if c, ok := plan.Exact("0.171.0"); ok && !slices.Contains(c.Env, "CODEX_RELEASE=0.171.0") {
			t.Fatalf("codex reinstall = %+v, want the installer with CODEX_RELEASE", c)
		}
		return
	}
	f.upgrade = func(AgentCommand) error {
		f.write(filepath.Join(release("0.172.0"), "bin", "codex"), "broken 0.172.0")
		f.symlink(release("0.172.0"), filepath.Join(standalone, "current"))
		f.write(filepath.Join(standalone, "selection-history"), "0.172.0\n0.171.0\n")
		return os.RemoveAll(release("0.171.0"))
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLICodex})

	if sts := f.statuses(); lastState(sts) != protocol.AgentUpdateRolledBack {
		got := sts[len(sts)-1]
		t.Fatalf("last = %+v, want rolled_back", got)
	}
	if got := f.read(f.bin); got != "0.171.0" {
		t.Fatalf("codex runs %q, want 0.171.0", got)
	}
	if got := f.read(filepath.Join(release("0.171.0"), "codex-resources", "a.txt")); got != "resource" {
		t.Fatalf("restored release resources = %q", got)
	}
	if got := f.read(filepath.Join(standalone, "selection-history")); got != "0.171.0\n0.170.0" {
		t.Fatalf("selection-history = %q", got)
	}
}

// TestAgentUpdateRollsBackASingleBinary: an updater that rewrites its one binary in
// place (agy, kiro-cli, copilot, opencode) gets the copy kept before the update back.
func TestAgentUpdateRollsBackASingleBinary(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.write(f.path(".local", "bin", "agy"), "1.5.25")
	f.bin = f.path(".local", "bin", "agy")
	f.upgrade = func(AgentCommand) error {
		f.write(f.bin, "broken 1.6.0")
		return nil
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIAgy})
	if got := lastState(f.statuses()); got != protocol.AgentUpdateRolledBack {
		t.Fatalf("state = %q, want rolled_back", got)
	}
	if got := f.read(f.bin); got != "1.5.25" {
		t.Fatalf("agy = %q, want 1.5.25 back", got)
	}
}

// TestAgentUpdateRollsBackMuse: muse's launcher installs muse-bin-<v>, rewrites
// .muse-version and deletes the other muse-bin-*; the rollback brings back the old
// binary and the pointer, and the update itself is the launcher's install mode.
func TestAgentUpdateRollsBackMuse(t *testing.T) {
	f := newFakeAgentUpdate(t)
	dir := f.path(".local", "bin")
	f.write(filepath.Join(dir, "muse-bin-1.4.28-R1"), "1.4.28")
	f.write(filepath.Join(dir, ".muse-version"), "1.4.28-R1")
	f.write(filepath.Join(dir, "muse"), "launcher v4")
	f.bin = filepath.Join(dir, "muse")
	f.probe = func(args []string) ([]byte, error) {
		ver := f.read(filepath.Join(dir, ".muse-version"))
		content := f.read(filepath.Join(dir, "muse-bin-"+ver))
		v, broken := strings.CutPrefix(content, "broken ")
		if broken && slices.Contains(args, "--help") {
			return nil, errors.New("exit status 2")
		}
		return []byte("Muse Code " + v), nil
	}
	f.upgrade = func(c AgentCommand) error {
		if !slices.Contains(c.Env, "MUSE_LAUNCHER_INSTALL=1") || len(c.Args) != 0 {
			t.Errorf("muse update = %+v, want the launcher's install mode", c)
		}
		f.write(filepath.Join(dir, "muse-bin-1.4.29-R2"), "broken 1.4.29")
		f.write(filepath.Join(dir, ".muse-version"), "1.4.29-R2")
		return os.Remove(filepath.Join(dir, "muse-bin-1.4.28-R1"))
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIMuse})
	sts := f.statuses()
	if got := lastState(sts); got != protocol.AgentUpdateRolledBack {
		t.Fatalf("state = %q (%+v), want rolled_back", got, sts)
	}
	if got := f.read(filepath.Join(dir, ".muse-version")); got != "1.4.28-R1" {
		t.Fatalf(".muse-version = %q", got)
	}
	if got := f.read(filepath.Join(dir, "muse-bin-1.4.28-R1")); got != "1.4.28" {
		t.Fatalf("muse-bin-1.4.28-R1 = %q", got)
	}
}

// TestAgentUpdateRollbackThatFailsReportsFailed: when the restored install fails too,
// the machine says so (failed) rather than claiming a rollback.
func TestAgentUpdateRollbackThatFailsReportsFailed(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.write(f.path(".local", "bin", "agy"), "1.5.25")
	f.bin = f.path(".local", "bin", "agy")
	calls := 0
	f.probe = func(args []string) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte("1.5.25"), nil // the running version, before the update
		}
		return nil, errors.New("exit status 1")
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIAgy})
	sts := f.statuses()
	if got := lastState(sts); got != protocol.AgentUpdateFailed || !strings.Contains(sts[len(sts)-1].Error, "fails too") {
		t.Fatalf("last = %+v, want failed naming the restored install", sts[len(sts)-1])
	}
}

// TestAgentUpdateFailedInstallChangesNothing: an installer that fails while the CLI
// still runs the version it did is a plain failure: nothing to roll back.
func TestAgentUpdateFailedInstallChangesNothing(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.claudeLayout("2.1.0")
	f.upgrade = func(AgentCommand) error { return errors.New("exit status 1") }
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude})
	sts := f.statuses()
	if got := lastState(sts); got != protocol.AgentUpdateFailed {
		t.Fatalf("state = %q, want failed", got)
	}
	if _, ok := agentpin.Pin("claude"); ok {
		t.Fatal("a failed install with nothing changed pinned the agent")
	}
	if got := f.lkgDirs(); len(got) != 0 {
		t.Fatalf("LKG root = %v, want empty", got)
	}
}

// TestAgentUpdateInstallsThePinnedVersion: a pin to a version installs exactly it
// through the CLI's own command, reports pinned, and does nothing when it is already
// there; an agent that can't install a given version says so and changes nothing.
func TestAgentUpdateInstallsThePinnedVersion(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.claudeLayout("2.1.0")
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude, Version: "2.1.0"})
	if got := lastState(f.statuses()); got != protocol.AgentUpdatePinned || len(f.cmds) != 0 {
		t.Fatalf("pinned at the running version: state %q, commands %+v", got, f.cmds)
	}

	f.upgrade = f.claudeUpdatesTo("2.0.5", "2.0.5", "2.1.0")
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIClaude, Version: "v2.0.5"})
	sts := f.statuses()
	if got := lastState(sts); got != protocol.AgentUpdatePinned || sts[len(sts)-1].NewVersion != "2.0.5" {
		t.Fatalf("pin install = %+v", sts)
	}
	if len(f.cmds) != 1 || !slices.Equal(f.cmds[0].Args, []string{"install", "2.0.5"}) {
		t.Fatalf("commands = %+v, want claude install 2.0.5", f.cmds)
	}

	g := newFakeAgentUpdate(t)
	g.write(g.path(".local", "bin", "agy"), "1.5.25")
	g.bin = g.path(".local", "bin", "agy")
	g.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLIAgy, Version: "1.4.0"})
	sts = g.statuses()
	if got := lastState(sts); got != protocol.AgentUpdateUnsupported || !strings.Contains(sts[len(sts)-1].Error, "can't install a given version") || len(g.cmds) != 0 {
		t.Fatalf("agy pin = %+v, commands %+v", sts, g.cmds)
	}
}

// TestAgentUpdateKeepsOneLKG: keeping an agent's install again replaces the one kept
// before; nothing piles up beside it.
func TestAgentUpdateKeepsOneLKG(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.write(f.path(".local", "bin", "kiro-cli"), "3.9.0")
	f.bin = f.path(".local", "bin", "kiro-cli")
	plan, reason := DetectAgentUpgrade(protocol.AgentCLIKiro, f.bin, f.bin)
	if reason != "" {
		t.Fatal(reason)
	}
	for _, v := range []string{"3.9.0", "3.10.0"} {
		f.write(f.bin, v)
		if _, err := snapshotAgent(context.Background(), plan.lkg, plan, protocol.AgentCLIKiro, v); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.lkgDirs(); !slices.Equal(got, []string{"kiro"}) {
		t.Fatalf("LKG root = %v, want [kiro]", got)
	}
	data, _ := os.ReadDir(filepath.Join(agentLKGRoot(), "kiro", "data"))
	if len(data) != 1 {
		t.Fatalf("kiro LKG holds %d files, want 1", len(data))
	}
	raw, err := os.ReadFile(filepath.Join(agentLKGRoot(), "kiro", "lkg.json"))
	if err != nil || !strings.Contains(string(raw), `"version":"3.10.0"`) {
		t.Fatalf("lkg.json = %s %v", raw, err)
	}
}

// TestAgentUpdateRollsBackAnNpmInstall: an npm install is kept as the running version's
// package tarball (npm pack) and put back with npm install of it, in the same prefix.
func TestAgentUpdateRollsBackAnNpmInstall(t *testing.T) {
	f := newFakeAgentUpdate(t)
	prefix := f.path("npm-global")
	f.write(filepath.Join(prefix, "bin", "npm"), "")
	cli := filepath.Join(prefix, "lib", "node_modules", "@openai", "codex", "bin", "codex.js")
	f.write(cli, "0.50.0")
	f.bin = cli
	f.upgrade = func(c AgentCommand) error {
		switch {
		case slices.Contains(c.Args, "pack"):
			dest := c.Args[slices.Index(c.Args, "--pack-destination")+1]
			f.write(filepath.Join(dest, "openai-codex-0.50.0.tgz"), "tarball")
		case slices.Contains(c.Args, "@openai/codex@latest"):
			f.write(cli, "broken 0.51.0") // needs a newer Node: it can't start
		case strings.HasSuffix(c.Args[len(c.Args)-1], ".tgz"):
			f.write(cli, "0.50.0")
		}
		return nil
	}
	f.d.runAgentUpdate(protocol.WorkerAgentUpdate{Agent: protocol.AgentCLICodex})
	if got := lastState(f.statuses()); got != protocol.AgentUpdateRolledBack {
		t.Fatalf("state = %q, want rolled_back (commands %+v)", got, f.cmds)
	}
	if len(f.cmds) != 3 {
		t.Fatalf("commands = %+v, want pack, install latest, install tarball", f.cmds)
	}
	if want := []string{"pack", "@openai/codex@0.50.0"}; !slices.Equal(f.cmds[0].Args[:2], want) {
		t.Fatalf("pack = %q", f.cmds[0].Args)
	}
	restore := f.cmds[2].Args
	if real, err := filepath.EvalSymlinks(prefix); err == nil {
		prefix = real
	}
	if !slices.Contains(restore, "--prefix") || !slices.Contains(restore, prefix) || !strings.HasSuffix(restore[len(restore)-1], "openai-codex-0.50.0.tgz") {
		t.Fatalf("restore = %q, want npm install -g --prefix %s <tarball>", restore, prefix)
	}
}

// TestLKGEntriesOfPi: pi's LKG holds its launcher's link, the launcher, the
// current-version pointer and the release directory it names.
func TestLKGEntriesOfPi(t *testing.T) {
	f := newFakeAgentUpdate(t)
	f.write(f.path(".pi", "agent", "bin", "pi"), "#!/bin/sh\n")
	f.write(f.path(".pi", "agent", "install", "current-version"), "1.8.0\n")
	f.write(f.path(".pi", "agent", "install", "releases", "1.8.0", "node_modules", ".bin", "pi"), "pi")
	f.symlink(f.path(".pi", "agent", "bin", "pi"), f.path(".local", "bin", "pi"))
	entries, err := lkgFSEntries(lkgFS{bin: f.path(".local", "bin", "pi"), extras: piLKGExtras}, "1.8.0")
	if err != nil {
		t.Fatal(err)
	}
	// Entries are kept at their real paths (home itself is reached through a link).
	real, err := filepath.EvalSymlinks(f.home)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]lkgEntryKind{}
	for _, e := range entries {
		p := e.Path
		if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			p = filepath.Join(dir, filepath.Base(p)) // a link's path may be spelled short
		}
		rel, _ := filepath.Rel(real, p)
		got[filepath.ToSlash(rel)] = e.Kind
	}
	want := map[string]lkgEntryKind{
		".local/bin/pi":                     lkgEntryLink,
		".pi/agent/bin/pi":                  lkgEntryFile,
		".pi/agent/install/current-version": lkgEntryFile,
		".pi/agent/install/releases/1.8.0":  lkgEntryDir,
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("entries = %v, want %v", got, want)
		}
	}
}

// TestAgentUpdateAndLaunchExcludeEachOther: no launch of an agent starts while its CLI
// is being updated, and no update starts while a launch of it is starting.
func TestAgentUpdateAndLaunchExcludeEachOther(t *testing.T) {
	var u agentUpdater
	release, err := u.beginLaunch("claude")
	if err != nil {
		t.Fatal(err)
	}
	if u.beginUpdate("claude") {
		t.Fatal("an update began while a launch was starting")
	}
	if !u.beginUpdate("codex") {
		t.Fatal("a claude launch blocked a codex update")
	}
	release()
	release() // idempotent
	if !u.beginUpdate("claude") {
		t.Fatal("the update could not begin after the launch registered")
	}
	if _, err := u.beginLaunch("Claude"); !errors.Is(err, errAgentUpdating) {
		t.Fatalf("launch during the update = %v, want errAgentUpdating", err)
	}
	u.endUpdate("claude")
	if _, err := u.beginLaunch("claude"); err != nil {
		t.Fatalf("launch after the update = %v", err)
	}
}
