package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/agentpin"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shellenv"
	"github.com/BryanSant/syre/internal/worker/shells"
)

const agentProbeTimeout = 15 * time.Second

// agentUpdateTimeout bounds each step of an update (the snapshot, the installer, the
// rollback) on its own, so a slow step never leaves the next one an expired deadline.
// A variable for tests.
var agentUpdateTimeout = 5 * time.Minute

// agentUpdateStep is a fresh deadline for one step of an update.
func agentUpdateStep() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), agentUpdateTimeout)
}

// errAgentUpdating is a launch refused because the agent's CLI is being updated.
var errAgentUpdating = errors.New("its CLI is being updated on this machine; try again in a minute")

// agentUpdater serializes coding-agent CLI updates against launches of the same agent:
// an update runs only while no session of the agent runs or is starting, and no session
// of it starts until the update ends. So a binary is never replaced under a running
// agent (which Windows refuses outright, and which on other systems leaves a running
// agent loading files of two versions).
type agentUpdater struct {
	mu        sync.Mutex
	updating  map[string]bool
	launching map[string]int
}

// beginLaunch admits a launch of agent, refusing it while agent is being updated. The
// caller releases it once its session is registered where agentInUse sees it.
func (u *agentUpdater) beginLaunch(agent string) (release func(), err error) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.updating[agent] {
		return func() {}, fmt.Errorf("%s can't start: %w", agent, errAgentUpdating)
	}
	if u.launching == nil {
		u.launching = map[string]int{}
	}
	u.launching[agent]++
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			if u.launching[agent]--; u.launching[agent] <= 0 {
				delete(u.launching, agent)
			}
			u.mu.Unlock()
		})
	}, nil
}

// beginUpdate claims agent for an update: false while one runs or a launch is starting.
func (u *agentUpdater) beginUpdate(agent string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.updating[agent] || u.launching[agent] > 0 {
		return false
	}
	if u.updating == nil {
		u.updating = map[string]bool{}
	}
	u.updating[agent] = true
	return true
}

func (u *agentUpdater) endUpdate(agent string) {
	u.mu.Lock()
	delete(u.updating, agent)
	u.mu.Unlock()
}

// AgentCommand is one deterministic command of an agent CLI update: Env is added to the
// user's environment.
type AgentCommand struct {
	Binary string
	Args   []string
	Env    []string
}

// AgentUpgradePlan is how one install of an agent CLI is updated, pinned and kept.
type AgentUpgradePlan struct {
	Method protocol.AgentUpdateMethod
	// Latest installs the latest release.
	Latest AgentCommand
	// exact installs exactly a version (nil when the install can't).
	exact func(version string) AgentCommand
	// lkg is how the running install is kept as the last known good one.
	lkg lkgSource
}

// Exact is the command installing exactly version (false when this install can't).
func (p AgentUpgradePlan) Exact(version string) (AgentCommand, bool) {
	if p.exact == nil || version == "" || !protocol.ValidPinVersion(version) {
		return AgentCommand{}, false
	}
	return p.exact(strings.TrimPrefix(version, "v")), true
}

// runAgentUpgradeCmd runs one update command. Replaced in unit tests.
var runAgentUpgradeCmd = func(ctx context.Context, c AgentCommand) ([]byte, error) {
	return executil.ProbeWith(ctx, agentUpdateTimeout, executil.ProbeOptions{Combined: true, Env: mergeEnv(shellenv.Environ(), c.Env)}, c.Binary, c.Args...)
}

// mergeEnv is base with add (KEY=VALUE) replacing the keys it sets, as chat.MergeEnv
// compares them (case-insensitively on Windows only).
func mergeEnv(base, add []string) []string {
	over := make(map[string]string, len(add))
	for _, kv := range add {
		k, v, _ := strings.Cut(kv, "=")
		over[k] = v
	}
	return chat.MergeEnv(base, over)
}

// findAgentBinary is replaced in unit tests.
var findAgentBinary = findAgentCLI

// findAgentCLI finds agent's CLI by its driver, which knows the executable's name when
// it is not the agent's (kiro runs kiro-cli).
func findAgentCLI(agent string) (string, bool) {
	if d, ok := drivers.DefaultRegistry.Get(agent); ok {
		return d.Detect()
	}
	return drivers.FindBinary(agent)
}

// runAgentProbe runs agent's CLI read-only (--version, --help) the way a session of it
// would run on this machine now, with its self-updater off. Replaced in unit tests.
var runAgentProbe = func(ctx context.Context, agent protocol.AgentCLI, bin string, args ...string) ([]byte, error) {
	env := make([]string, 0, 4)
	for k, v := range agentpin.ProbeEnv(string(agent)) {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	full := append(agentpin.LaunchArgs(string(agent)), args...)
	return executil.ProbeWith(ctx, agentProbeTimeout, executil.ProbeOptions{Combined: true, Env: mergeEnv(shellenv.Environ(), env)}, bin, full...)
}

// agentHealth checks an agent's CLI after a change: it must report a version and answer
// --help (a launch that needs no network), so a release that can't start (a broken
// download, a Node too old for it) fails here and not in someone's session.
func agentHealth(ctx context.Context, agent protocol.AgentCLI, bin string) (string, error) {
	out, err := runAgentProbe(ctx, agent, bin, "--version")
	ver := extractVersion(string(out))
	if ver == "" {
		if err == nil {
			err = errors.New("printed no version")
		}
		return "", fmt.Errorf("%s --version: %w: %s", agent, err, textutil.TruncateBytes(strings.TrimSpace(string(out)), 300))
	}
	if out, err := runAgentProbe(ctx, agent, bin, "--help"); err != nil {
		return ver, fmt.Errorf("%s --help: %w: %s", agent, err, textutil.TruncateBytes(strings.TrimSpace(string(out)), 300))
	}
	return ver, nil
}

// agentVersion is the running version ("" when the CLI prints none).
func agentVersion(ctx context.Context, agent protocol.AgentCLI, bin string) string {
	out, _ := runAgentProbe(ctx, agent, bin, "--version")
	return extractVersion(string(out))
}

// agentProcessCount counts the processes on this machine running agent's CLI, Syre's
// own or not (a user's terminal session holds the binary too). Replaced in unit tests.
var agentProcessCount = func(agent string) int {
	src := shells.OSSource()
	snap, err := src.Snapshot()
	if err != nil {
		return 0
	}
	n := 0
	for _, p := range snap {
		// By what the process runs, as the activity tree tells it: kiro's binary is
		// kiro-cli, and pi is a node process.
		if !p.Zombie && ownership.AgentOf(p.Name, func() []string { return src.Argv(p.PID) }) == agent {
			n++
		}
	}
	return n
}

func (d *Daemon) handleAgentUpdateMessage(env protocol.Envelope) bool {
	if env.Type != protocol.MsgWorkerAgentUpdate {
		return false
	}
	req, err := protocol.DecodePayload[protocol.WorkerAgentUpdate](env)
	if err != nil {
		return true
	}
	// An agent Syre doesn't update is refused by runAgentUpdate (DetectAgentUpgrade).
	if req.Agent == "" {
		return true
	}
	go d.runAgentUpdate(req)
	return true
}

func (d *Daemon) sendAgentUpdateStatus(st protocol.WorkerAgentUpdateStatus) {
	d.sendJSON(protocol.MsgWorkerAgentUpdateStatus, st)
}

// agentInUse says what runs agent on this machine ("" when nothing does): an open chat,
// a task, or any process of its CLI.
func (d *Daemon) agentInUse(agent string) string {
	if d.chat != nil {
		for _, c := range d.chat.Chats() {
			if strings.EqualFold(c.Agent, agent) && (c.Open || c.TurnActive) {
				return "a chat has " + agent + " open"
			}
		}
	}
	if d.runner != nil && d.runner.AgentTasks(agent) > 0 {
		return "a task is running " + agent
	}
	if n := agentProcessCount(agent); n > 0 {
		return fmt.Sprintf("%d %s process(es) are running on this machine", n, agent)
	}
	return ""
}

// runAgentUpdate updates agent's CLI (to req.Version when the agent is pinned to one)
// when nothing on this machine runs it; otherwise it reports busy and changes nothing
// (the hub asks again later). It never stops a session. Before it changes anything it
// keeps the running install as the agent's last known good one; a new version that
// fails its health check is rolled back to it.
func (d *Daemon) runAgentUpdate(req protocol.WorkerAgentUpdate) {
	u := &agentUpdateRun{d: d, req: req, a: req.Agent, agent: string(req.Agent)}
	agent := u.agent
	u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateChecking})
	if !u.plan() {
		return
	}
	plan := u.upgrade

	if !d.agentUpd.beginUpdate(agent) {
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateBusy, Method: plan.Method,
			Error: "a session of " + agent + " is starting, or an update of it is running",
		})
		return
	}
	defer d.agentUpd.endUpdate(agent)
	if use := d.agentInUse(agent); use != "" {
		u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateBusy, Method: plan.Method, Error: use})
		return
	}

	ctx, cancel := agentUpdateStep()
	defer cancel()

	u.oldVer = agentVersion(ctx, u.a, u.bin)
	cmd, ok := u.command()
	if !ok {
		return
	}

	lkg, err := snapshotAgent(ctx, plan.lkg, plan, u.a, u.oldVer)
	if err != nil {
		d.logger.Warn("agent CLI update: could not keep the last known good install", "agent", agent, "err", err)
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateFailed, OldVersion: u.oldVer, Method: plan.Method,
			Error: "could not keep the running " + agent + " to roll back to, so nothing was changed: " + err.Error(),
		})
		return
	}
	u.lkg = lkg
	u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateUpdating, OldVersion: u.oldVer, Method: plan.Method})

	upCtx, upCancel := agentUpdateStep()
	u.out, u.runErr = runAgentUpgradeCmd(upCtx, cmd)
	upCancel()
	// The health checks run after the installer, however long it took: each probe is
	// bounded by agentProbeTimeout.
	u.newVer, u.healthErr = agentHealth(context.Background(), u.a, u.bin)
	defer d.refreshFactsSoon()

	if u.finishHealthy() {
		return
	}
	u.rollback()
}

// agentUpdateRun is the state one runAgentUpdate shares across its phases.
type agentUpdateRun struct {
	d     *Daemon
	req   protocol.WorkerAgentUpdate
	a     protocol.AgentCLI
	agent string

	bin     string
	upgrade AgentUpgradePlan
	oldVer  string
	lkg     *agentLKG

	out       []byte
	runErr    error
	newVer    string
	healthErr error
}

// send reports st for the run's agent.
func (u *agentUpdateRun) send(st protocol.WorkerAgentUpdateStatus) {
	st.Agent = u.a
	u.d.sendAgentUpdateStatus(st)
}

// plan finds the agent's binary and how to upgrade it; false means it reported why it
// can't (agent discovery off, a bad pin, not installed, or no upgrade path).
func (u *agentUpdateRun) plan() bool {
	agent := u.agent
	// A daemon that runs no agent CLI of the host (tests, the e2e suite) never updates one:
	// updates are on by default, and a test hub would otherwise upgrade the developer's.
	if agentDiscoveryDisabled() {
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateUnsupported,
			Error: DisableAgentDiscoveryEnv + " is set: this machine runs no agent CLI of its own",
		})
		return false
	}
	if !protocol.ValidPinVersion(u.req.Version) {
		u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateFailed, Error: fmt.Sprintf("%q is not a version", u.req.Version)})
		return false
	}
	bin, ok := findAgentBinary(agent)
	if !ok {
		u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateUnsupported, Error: agent + " is not installed on this machine"})
		return false
	}
	resolved := bin
	if r, err := filepath.EvalSymlinks(bin); err == nil && r != "" {
		resolved = r
	}
	plan, reason := DetectAgentUpgrade(u.a, bin, resolved)
	if reason != "" {
		u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateUnsupported, Error: reason})
		return false
	}
	u.bin, u.upgrade = bin, plan
	return true
}

// command picks the upgrade command: the latest version, or the pinned one; false means
// it reported that nothing is to be done (already at the pin) or the pin can't be
// installed.
func (u *agentUpdateRun) command() (AgentCommand, bool) {
	plan, oldVer, req := u.upgrade, u.oldVer, u.req
	cmd := plan.Latest
	if req.Version != "" {
		if protocol.SameVersion(oldVer, req.Version) {
			u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdatePinned, OldVersion: oldVer, NewVersion: oldVer, Method: plan.Method})
			return AgentCommand{}, false
		}
		exact, ok := plan.Exact(req.Version)
		if !ok {
			u.send(protocol.WorkerAgentUpdateStatus{
				State: protocol.AgentUpdateUnsupported, OldVersion: oldVer, Method: plan.Method,
				Error: fmt.Sprintf("%s can't install a given version through %s; it stays at %s", u.agent, plan.Method, textutil.FirstNonBlank(oldVer, "the installed version")),
			})
			return AgentCommand{}, false
		}
		cmd = exact
	}
	return cmd, true
}

// finishHealthy reports the outcome when the CLI passed its health check after the
// installer (updated, up to date, pinned, or the installer failed and nothing changed);
// false means the CLI is broken and must be rolled back.
func (u *agentUpdateRun) finishHealthy() bool {
	d, plan, oldVer, newVer, req, agent := u.d, u.upgrade, u.oldVer, u.newVer, u.req, u.agent
	switch {
	case u.healthErr == nil && (u.runErr == nil || !protocol.SameVersion(newVer, oldVer)):
		// Healthy (an installer that exits non-zero after installing still counts).
		u.lkg.drop()
		st := protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateUpToDate, OldVersion: oldVer, NewVersion: newVer, Method: plan.Method}
		switch {
		case req.Version != "" && protocol.SameVersion(newVer, req.Version):
			st.State = protocol.AgentUpdatePinned
		case req.Version != "":
			st.State = protocol.AgentUpdateFailed
			st.Error = fmt.Sprintf("installed %s, not the pinned %s", newVer, req.Version)
		case newVer != oldVer:
			st.State = protocol.AgentUpdateUpdated
		}
		d.logger.Info("agent CLI update finished", "agent", agent, "method", plan.Method, "from", oldVer, "to", newVer, "state", st.State)
		u.send(st)
		return true
	case u.healthErr == nil:
		// The installer failed and the CLI still runs the version it did: nothing changed.
		u.lkg.drop()
		errText := fmt.Sprintf("%v: %s", u.runErr, textutil.TruncateBytes(strings.TrimSpace(string(u.out)), 300))
		d.logger.Warn("agent CLI update failed", "agent", agent, "method", plan.Method, "err", errText)
		u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateFailed, OldVersion: oldVer, NewVersion: newVer, Method: plan.Method, Error: errText})
		return true
	}
	return false
}

// rollback puts the last known good install back after the update broke the CLI, pins
// the agent to it, and reports whether the restored install is healthy.
func (u *agentUpdateRun) rollback() {
	d, plan, oldVer, newVer, a, agent, lkg := u.d, u.upgrade, u.oldVer, u.newVer, u.a, u.agent, u.lkg
	// The CLI is broken: put the last known good install back.
	why := "failed its health check: " + u.healthErr.Error()
	if u.runErr != nil {
		why = fmt.Sprintf("update failed (%v: %s) and the CLI %s", u.runErr, textutil.TruncateBytes(strings.TrimSpace(string(u.out)), 300), why)
	}
	d.logger.Warn("agent CLI update broke the CLI", "agent", agent, "method", plan.Method, "from", oldVer, "err", why)
	if lkg == nil {
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateFailed, OldVersion: oldVer, NewVersion: newVer, Method: plan.Method,
			Error: why + "; " + noRollbackReason(plan.lkg),
		})
		return
	}
	restoreCtx, restoreCancel := agentUpdateStep()
	defer restoreCancel()
	if err := lkg.restore(restoreCtx); err != nil {
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateFailed, OldVersion: oldVer, NewVersion: newVer, Method: plan.Method,
			Error: why + "; rolling back failed: " + err.Error(),
		})
		return
	}
	// Pinned from here on (the hub pins it in the machine's policy too), so the health
	// check below and the next sessions run with the agent's self-updater off.
	agentpin.Hold(a, oldVer)
	restored, err := agentHealth(context.Background(), a, u.bin)
	if err != nil {
		u.send(protocol.WorkerAgentUpdateStatus{
			State: protocol.AgentUpdateFailed, OldVersion: oldVer, NewVersion: newVer, Method: plan.Method,
			Error: why + "; the restored " + textutil.FirstNonBlank(oldVer, "install") + " fails too: " + err.Error(),
		})
		return
	}
	d.logger.Warn("agent CLI rolled back", "agent", agent, "to", restored, "bad", newVer)
	u.send(protocol.WorkerAgentUpdateStatus{State: protocol.AgentUpdateRolledBack, OldVersion: restored, NewVersion: newVer, Method: plan.Method, Error: why})
}

// noRollbackReason says why an install had nothing to roll back to.
func noRollbackReason(src lkgSource) string {
	if n, ok := src.(lkgNone); ok {
		return "no rollback: " + n.reason
	}
	return "no rollback"
}

// refreshFactsSoon refreshes machine facts so the hub records the agent's version now.
func (d *Daemon) refreshFactsSoon() {
	if !d.hubConnected() {
		return
	}
	go func() {
		fctx, fcancel := context.WithTimeout(context.Background(), factsRefreshBudget)
		defer fcancel()
		facts := d.refreshFacts(fctx)
		d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
	}()
}

// agentInstaller is an agent's official install script.
type agentInstaller struct {
	// unix is the shell installer (run as curl -fsSL <url> | bash); windows the
	// PowerShell one. "" when the agent has none there.
	unix, windows string
	// versionEnv is the variable the installer reads a version from ("" none).
	versionEnv string
	// unixVersionArgs are the script's arguments installing a version ("{version}"
	// stands for it); windowsVersionArg passes the version as the PowerShell script's
	// first argument.
	unixVersionArgs   []string
	windowsVersionArg bool
	// env is always set for it (non-interactive switches).
	env []string
}

// command is the installer's command for version ("" the latest), and whether there is
// one on this OS.
func (i agentInstaller) command(version string) (AgentCommand, bool) {
	env := slices.Clone(i.env)
	if runtime.GOOS == "windows" {
		if i.windows == "" || (version != "" && i.versionEnv == "" && !i.windowsVersionArg) {
			return AgentCommand{}, false
		}
		ps, ok := drivers.FindBinary("powershell")
		if !ok {
			return AgentCommand{}, false
		}
		script := "& ([scriptblock]::Create((Invoke-RestMethod '" + i.windows + "')))"
		if version != "" {
			env = append(env, "SYRE_AGENT_VERSION="+version)
			if i.versionEnv != "" {
				env = append(env, i.versionEnv+"="+version)
			}
			if i.windowsVersionArg {
				script += " $env:SYRE_AGENT_VERSION"
			}
		}
		return AgentCommand{Binary: ps, Args: []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script}, Env: env}, true
	}
	if i.unix == "" || (version != "" && i.versionEnv == "" && i.unixVersionArgs == nil) {
		return AgentCommand{}, false
	}
	bash, ok := drivers.FindBinary("bash")
	if !ok {
		return AgentCommand{}, false
	}
	if _, ok := drivers.FindBinary("curl"); !ok {
		return AgentCommand{}, false
	}
	// The URL and arguments reach the script as positional parameters, never as shell text.
	args := []string{"-c", `curl -fsSL "$1" | bash -s -- "${@:2}"`, "syre-agent-installer", i.unix}
	if version != "" {
		if i.versionEnv != "" {
			env = append(env, i.versionEnv+"="+version)
		}
		for _, a := range i.unixVersionArgs {
			args = append(args, strings.ReplaceAll(a, "{version}", version))
		}
	}
	return AgentCommand{Binary: bash, Args: args, Env: env}, true
}

// agentUpdateSpec is how one coding agent's CLI is known to be installed, updated and
// kept.
type agentUpdateSpec struct {
	// packages are the npm packages that install the CLI. A CLI found inside any other
	// package is not updated: Syre never installs a package it has not named here.
	packages []string
	// native is the CLI's own update command (nil Args and Env when it has none).
	native *AgentCommand
	// nativeExact is its own command installing a given version ("{version}" stands
	// for it); nil when it has none.
	nativeExact []string
	// installer is the official install script: the update when there's no native
	// command, and the exact-version install when the native one can't.
	installer agentInstaller
	// pkgMoved maps a package the CLI was published as before to the one it moved to:
	// the old one gets no new releases, so its install is reported, never upgraded.
	pkgMoved map[string]string
	// lkgExtras are the agent's own files beside the binary that select the version
	// it runs (pointer files, the versioned binary a launcher runs).
	lkgExtras func(resolved, version string) []string
	// installFromNPM installs the CLI from packages[0] even where it has an installer;
	// npmInstallFlags are added to that npm install.
	installFromNPM  bool
	npmInstallFlags []string
}

// agentUpdateSpecs are the agents whose CLIs Syre updates. An agent not listed here is
// never updated, whatever the hub asks. Each was read from the CLI's --help, its
// installer scripts and its docs (docs/design/agent-cli-updates.md has the table).
var agentUpdateSpecs = map[protocol.AgentCLI]agentUpdateSpec{
	protocol.AgentCLIClaude: {
		packages:    []string{"@anthropic-ai/claude-code"},
		native:      &AgentCommand{Args: []string{"update"}},
		nativeExact: []string{"install", "{version}"},
		installer:   agentInstaller{unix: "https://claude.ai/install.sh", windows: "https://claude.ai/install.ps1", unixVersionArgs: []string{"{version}"}, windowsVersionArg: true},
	},
	protocol.AgentCLICodex: {
		packages:  []string{"@openai/codex"},
		native:    &AgentCommand{Args: []string{"update"}},
		installer: agentInstaller{unix: "https://chatgpt.com/codex/install.sh", windows: "https://chatgpt.com/codex/install.ps1", versionEnv: "CODEX_RELEASE", env: []string{"CODEX_NON_INTERACTIVE=1"}},
		lkgExtras: codexLKGExtras,
	},
	protocol.AgentCLICopilot: {
		packages: []string{"@github/copilot"},
		native:   &AgentCommand{Args: []string{"update"}},
		// The shell installer takes VERSION; on Windows it defers to winget, which Syre
		// doesn't drive.
		installer: agentInstaller{unix: "https://gh.io/copilot-install", versionEnv: "VERSION"},
	},
	protocol.AgentCLIGrok: {
		native:      &AgentCommand{Args: []string{"update"}},
		nativeExact: []string{"update", "--version", "{version}"},
		installer:   agentInstaller{unix: "https://x.ai/cli/install.sh", windows: "https://x.ai/cli/install.ps1"},
	},
	protocol.AgentCLIAgy: {
		native:    &AgentCommand{Args: []string{"update"}},
		installer: agentInstaller{unix: "https://antigravity.google/cli/install.sh", windows: "https://antigravity.google/cli/install.ps1"},
	},
	// muse has no update command: its launcher is its installer, and with
	// MUSE_LAUNCHER_INSTALL=1 it installs the latest binary and exits. It installs no
	// given version.
	// Its Windows installer refuses Windows (muse runs in WSL there).
	protocol.AgentCLIMuse: {
		native:    &AgentCommand{Env: []string{"MUSE_LAUNCHER_INSTALL=1"}},
		installer: agentInstaller{unix: "https://dev.meta.ai/install.sh"},
		lkgExtras: museLKGExtras,
	},
	// No Windows installer: there it installs from npm.
	protocol.AgentCLIOpenCode: {
		packages:    []string{"opencode-ai"},
		native:      &AgentCommand{Args: []string{"upgrade"}},
		nativeExact: []string{"upgrade", "{version}"},
		installer:   agentInstaller{unix: "https://opencode.ai/install"},
	},
	protocol.AgentCLIKiro: {
		native:    &AgentCommand{Args: []string{"update"}},
		installer: agentInstaller{unix: "https://cli.kiro.dev/install", unixVersionArgs: []string{"--version", "{version}", "--force"}},
	},
	// pi installs from npm (its own advice): its installers prompt without a terminal.
	protocol.AgentCLIPi: {
		packages:        []string{"@earendil-works/pi-coding-agent"},
		installFromNPM:  true,
		npmInstallFlags: []string{"--ignore-scripts"},
		native:          &AgentCommand{Args: []string{"update", "self"}},
		pkgMoved:        map[string]string{"@mariozechner/pi-coding-agent": "@earendil-works/pi-coding-agent"},
		lkgExtras:       piLKGExtras,
	},
}

// codexLKGExtras keeps codex's selection-history (current and previous release, which
// its pruning spares) with the release.
func codexLKGExtras(resolved, _ string) []string {
	for dir := filepath.Dir(resolved); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "standalone" {
			if p := filepath.Join(dir, "selection-history"); regularFileExists(p) {
				return []string{p}
			}
			return nil
		}
	}
	return nil
}

// museLKGExtras keeps what muse's launcher runs: .muse-version names muse-bin-<v>
// beside it (which the launcher deletes after an update).
func museLKGExtras(resolved, _ string) []string {
	dir := filepath.Dir(resolved)
	var out []string
	for _, name := range []string{".muse-version", ".muse-release-info.json", ".muse-launcher.ps1"} {
		if p := filepath.Join(dir, name); regularFileExists(p) {
			out = append(out, p)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, ".muse-version")); err == nil {
		v := strings.TrimSpace(string(raw))
		for _, name := range []string{"muse-bin-" + v, "muse-bin-" + v + ".exe"} {
			if p := filepath.Join(dir, name); v != "" && regularFileExists(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// piLKGExtras keeps pi's install/current-version and the release it names (pi's
// launcher, bin/pi, reads one to run the other).
func piLKGExtras(resolved, _ string) []string {
	install := filepath.Join(filepath.Dir(filepath.Dir(resolved)), "install")
	cur := filepath.Join(install, "current-version")
	raw, err := os.ReadFile(cur)
	if err != nil {
		return nil
	}
	out := []string{cur}
	if v := strings.TrimSpace(string(raw)); v != "" && !strings.ContainsAny(v, `/\`) {
		if rel := filepath.Join(install, "releases", v); dirExists(rel) {
			out = append(out, rel)
		}
	}
	return out
}

func regularFileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// DetectAgentUpgrade works out how agent's CLI (bin on PATH, resolved through links) was
// installed and returns how that same install is updated, pinned and kept, or a
// non-empty reason it is left alone. It only ever upgrades through the installer that
// owns the binary (Homebrew, mise, the npm prefix it lives in, the CLI's own updater or
// its official installer): it never installs a second copy somewhere else.
func DetectAgentUpgrade(agent protocol.AgentCLI, bin, resolved string) (AgentUpgradePlan, string) {
	spec, ok := agentUpdateSpecs[agent]
	if !ok {
		return AgentUpgradePlan{}, "Syre does not update " + string(agent)
	}
	slash := filepath.ToSlash(resolved)
	low := strings.ToLower(slash)

	// WSL sees a Windows install under /mnt/<drive>: upgrading it from Linux would run
	// Linux installers over Windows files. It is updated from the Windows side.
	if runtime.GOOS == "linux" && strings.HasPrefix(low, "/mnt/") {
		return AgentUpgradePlan{}, fmt.Sprintf("%s (%s) is a Windows install; update it from Windows", agent, resolved)
	}

	// 1. Homebrew formula or cask (macOS / Linuxbrew).
	if runtime.GOOS != "windows" {
		if plan, ok := detectHomebrewAgentUpgrade(resolved); ok {
			return plan, ""
		}
	}

	// 2. mise-managed install.
	if plan, ok := detectMiseAgentUpgrade(resolved); ok {
		return plan, ""
	}

	// 3. A Node package manager: the binary is inside node_modules/<pkg>, directly or
	// behind a Windows npm shim (claude.cmd) that names it.
	nodePath := slash
	if extractNodePackageName(nodePath) == "" {
		nodePath = npmShimTarget(bin)
	}
	if pkg := extractNodePackageName(nodePath); pkg != "" {
		if to, ok := spec.pkgMoved[pkg]; ok {
			return AgentUpgradePlan{}, fmt.Sprintf("%s comes from npm package %s, which moved to %s; install %s to get updates", agent, pkg, to, to)
		}
		if !slices.Contains(spec.packages, pkg) {
			return AgentUpgradePlan{}, fmt.Sprintf("%s comes from npm package %s, which Syre does not know as %s", agent, pkg, agent)
		}
		return nodePackageUpgrade(nodePath, pkg)
	}

	// 4. A native install: the CLI's own updater, else its official installer.
	plan := AgentUpgradePlan{Method: protocol.AgentUpdateNative, lkg: lkgFS{bin: bin, extras: spec.lkgExtras}}
	installerExact := func(v string) (AgentCommand, bool) { return spec.installer.command(v) }
	switch {
	case spec.native != nil:
		plan.Latest = AgentCommand{Binary: bin, Args: slices.Clone(spec.native.Args), Env: slices.Clone(spec.native.Env)}
	default:
		cmd, ok := spec.installer.command("")
		if !ok {
			return AgentUpgradePlan{}, fmt.Sprintf("%s (%s) has no update command and no installer Syre can run here", agent, resolved)
		}
		plan.Method, plan.Latest = protocol.AgentUpdateInstaller, cmd
	}
	switch {
	case spec.nativeExact != nil:
		tmpl := slices.Clone(spec.nativeExact)
		plan.exact = func(v string) AgentCommand {
			args := make([]string, len(tmpl))
			for i, a := range tmpl {
				args[i] = strings.ReplaceAll(a, "{version}", v)
			}
			return AgentCommand{Binary: bin, Args: args}
		}
	default:
		if _, ok := installerExact("0.0.0"); ok {
			plan.exact = func(v string) AgentCommand {
				cmd, _ := installerExact(v)
				return cmd
			}
		}
	}
	// codex on Windows links its release through junctions, which Syre can't recreate
	// atomically: it rolls back by installing the version it ran again.
	if agent == protocol.AgentCLICodex && runtime.GOOS == "windows" {
		plan.lkg = lkgReinstall{}
	}
	return plan, ""
}

// nodePackageUpgrade upgrades pkg in the package manager prefix that holds nodePath.
func nodePackageUpgrade(nodePath, pkg string) (AgentUpgradePlan, string) {
	low := strings.ToLower(nodePath)
	switch {
	case strings.Contains(low, "/pnpm/") || strings.Contains(low, "/.pnpm/"):
		if p, ok := drivers.FindBinary("pnpm"); ok {
			return globalAddPlan(protocol.AgentUpdatePNPM, p, pkg), ""
		}
		return AgentUpgradePlan{}, pkg + " was installed with pnpm, which is not on PATH"
	case strings.Contains(low, "/.bun/"):
		if b, ok := drivers.FindBinary("bun"); ok {
			return globalAddPlan(protocol.AgentUpdateBun, b, pkg), ""
		}
		return AgentUpgradePlan{}, pkg + " was installed with bun, which is not on PATH"
	}
	// npm: install into the prefix the package lives in (with that prefix's own npm when
	// it has one), not wherever the npm on PATH points (nvm and friends keep several).
	prefix := npmPrefix(nodePath)
	npm := ""
	if prefix != "" {
		for _, c := range []string{filepath.Join(prefix, "bin", "npm"), filepath.Join(prefix, "npm.cmd")} {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				npm = c
				break
			}
		}
	}
	if npm == "" {
		n, ok := drivers.FindBinary("npm")
		if !ok {
			return AgentUpgradePlan{}, pkg + " was installed with npm, which is not on PATH"
		}
		npm = n
	}
	args := []string{"install", "-g"}
	if prefix != "" {
		args = append(args, "--prefix", prefix)
	}
	return AgentUpgradePlan{
		Method: protocol.AgentUpdateNPM,
		Latest: AgentCommand{Binary: npm, Args: append(slices.Clone(args), pkg+"@latest")},
		exact: func(v string) AgentCommand {
			return AgentCommand{Binary: npm, Args: append(slices.Clone(args), pkg+"@"+v)}
		},
		lkg: lkgNPMPack{npm: npm, prefix: prefix, pkg: pkg},
	}, ""
}

// globalAddPlan updates a pnpm or bun global install of pkg (bin is the manager): a
// rollback installs the version it ran again.
func globalAddPlan(method protocol.AgentUpdateMethod, bin, pkg string) AgentUpgradePlan {
	return AgentUpgradePlan{
		Method: method,
		Latest: AgentCommand{Binary: bin, Args: []string{"add", "-g", pkg + "@latest"}},
		exact: func(v string) AgentCommand {
			return AgentCommand{Binary: bin, Args: []string{"add", "-g", pkg + "@" + v}}
		},
		lkg: lkgReinstall{},
	}
}

// npmPrefix is the npm global prefix holding a package path: <prefix>/lib/node_modules/…
// on Unix, <prefix>/node_modules/… on Windows ("" when the path has neither shape).
func npmPrefix(nodePath string) string {
	slash := filepath.ToSlash(nodePath)
	idx := strings.LastIndex(strings.ToLower(slash), "/node_modules/")
	if idx < 0 {
		return ""
	}
	prefix := slash[:idx]
	if p, ok := strings.CutSuffix(prefix, "/lib"); ok {
		prefix = p
	}
	if prefix == "" {
		return ""
	}
	return filepath.FromSlash(prefix)
}

// npmShimRe finds the package path in an npm shim (claude.cmd, claude.ps1, or the sh
// shim next to them): "%dp0%\node_modules\@anthropic-ai\claude-code\cli.js".
var npmShimRe = regexp.MustCompile(`node_modules[\\/](@[^\\/"'\s]+[\\/][^\\/"'\s]+|[^@\\/"'\s][^\\/"'\s]*)`)

// npmShimTarget returns the node_modules path an npm shim at bin launches, joined to the
// shim's directory ("" when bin is not such a shim).
func npmShimTarget(bin string) string {
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() || info.Size() > 64<<10 {
		return ""
	}
	raw, err := os.ReadFile(bin)
	if err != nil {
		return ""
	}
	m := npmShimRe.FindStringSubmatch(string(raw))
	if m == nil {
		return ""
	}
	return filepath.ToSlash(filepath.Join(filepath.Dir(bin), "node_modules", filepath.FromSlash(strings.ReplaceAll(m[1], `\`, "/"))))
}

func detectHomebrewAgentUpgrade(resolved string) (AgentUpgradePlan, bool) {
	parts := strings.Split(strings.TrimPrefix(filepath.ToSlash(resolved), "/"), "/")
	for i := len(parts) - 3; i >= 0; i-- {
		kind := parts[i]
		if kind != "Cellar" && kind != "Caskroom" {
			continue
		}
		prefix := "/" + strings.Join(parts[:i], "/")
		name := parts[i+1]
		brew := filepath.Join(prefix, "bin", "brew")
		if _, err := os.Stat(brew); err != nil {
			if b, ok := drivers.FindBinary("brew"); ok {
				brew = b
			} else {
				return AgentUpgradePlan{}, false
			}
		}
		none := lkgNone{reason: "Homebrew keeps no previous version Syre can put back"}
		if kind == "Caskroom" {
			return AgentUpgradePlan{Method: protocol.AgentUpdateHomebrew, Latest: AgentCommand{Binary: brew, Args: []string{"upgrade", "--cask", name}}, lkg: none}, true
		}
		return AgentUpgradePlan{Method: protocol.AgentUpdateHomebrew, Latest: AgentCommand{Binary: brew, Args: []string{"upgrade", name}}, lkg: none}, true
	}
	return AgentUpgradePlan{}, false
}

func detectMiseAgentUpgrade(resolved string) (AgentUpgradePlan, bool) {
	slash := filepath.ToSlash(resolved)
	idx := strings.Index(strings.ToLower(slash), "/mise/installs/")
	if idx < 0 {
		return AgentUpgradePlan{}, false
	}
	rest := slash[idx+len("/mise/installs/"):]
	tool, _, _ := strings.Cut(rest, "/")
	if tool == "" {
		return AgentUpgradePlan{}, false
	}
	mise, ok := drivers.FindBinary("mise")
	if !ok {
		return AgentUpgradePlan{}, false
	}
	// Read .mise.backend.toml if present to recover the short tool name.
	toolDir := filepath.FromSlash(slash[:idx+len("/mise/installs/")] + tool)
	name := tool
	if b, err := os.ReadFile(filepath.Join(toolDir, ".mise.backend.toml")); err == nil {
		for line := range strings.Lines(string(b)) {
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "short" {
				if v = strings.Trim(strings.TrimSpace(v), `"'`); v != "" {
					name = v
					break
				}
			}
		}
	}
	return AgentUpgradePlan{
		Method: protocol.AgentUpdateMise,
		Latest: AgentCommand{Binary: mise, Args: []string{"upgrade", name}},
		lkg:    lkgNone{reason: "mise keeps no previous version Syre can put back"},
	}, true
}

// extractNodePackageName finds "<pkg>" or "@<scope>/<pkg>" after the last "/node_modules/".
func extractNodePackageName(slashPath string) string {
	idx := strings.LastIndex(strings.ToLower(slashPath), "/node_modules/")
	if idx < 0 {
		return ""
	}
	rest := slashPath[idx+len("/node_modules/"):]
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" || strings.HasPrefix(parts[0], ".") {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 || parts[1] == "" {
			return ""
		}
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}
