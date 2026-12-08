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
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

const agentUpdateTimeout = 5 * time.Minute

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

// AgentUpgradePlan describes the deterministic command to upgrade one coding agent CLI.
type AgentUpgradePlan struct {
	Method protocol.AgentUpdateMethod
	Binary string
	Args   []string
}

// runAgentUpgradeCmd is replaced in unit tests.
var runAgentUpgradeCmd = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return executil.ProbeCombined(ctx, agentUpdateTimeout, bin, args...)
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

// probeAgentVersion is replaced in unit tests.
var probeAgentVersion = func(ctx context.Context, bin string) string {
	out, err := executil.ProbeCombined(ctx, 15*time.Second, bin, "--version")
	if err != nil && len(out) == 0 {
		return ""
	}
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
	go d.runAgentUpdate(req.Agent)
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

// runAgentUpdate upgrades agent's CLI when nothing on this machine runs it; otherwise it
// reports busy and changes nothing (the hub asks again later). It never stops a session.
func (d *Daemon) runAgentUpdate(a protocol.AgentCLI) {
	agent := string(a)
	// A daemon that runs no agent CLI of the host (tests, the e2e suite) never updates one:
	// updates are on by default, and a test hub would otherwise upgrade the developer's.
	if agentDiscoveryDisabled() {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a,
			State: protocol.AgentUpdateUnsupported,
			Error: DisableAgentDiscoveryEnv + " is set: this machine runs no agent CLI of its own",
		})
		return
	}
	bin, ok := findAgentBinary(agent)
	if !ok {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a,
			State: protocol.AgentUpdateUnsupported,
			Error: agent + " is not installed on this machine",
		})
		return
	}
	resolved := bin
	if r, err := filepath.EvalSymlinks(bin); err == nil && r != "" {
		resolved = r
	}
	plan, reason := DetectAgentUpgrade(a, bin, resolved)
	if reason != "" {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a,
			State: protocol.AgentUpdateUnsupported,
			Error: reason,
		})
		return
	}

	if !d.agentUpd.beginUpdate(agent) {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a, State: protocol.AgentUpdateBusy, Method: plan.Method,
			Error: "a session of " + agent + " is starting, or an update of it is running",
		})
		return
	}
	defer d.agentUpd.endUpdate(agent)
	if use := d.agentInUse(agent); use != "" {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a, State: protocol.AgentUpdateBusy, Method: plan.Method, Error: use,
		})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), agentUpdateTimeout)
	defer cancel()

	oldVer := probeAgentVersion(ctx, bin)
	d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
		Agent:      a,
		State:      protocol.AgentUpdateUpdating,
		OldVersion: oldVer,
		Method:     plan.Method,
	})

	out, err := runAgentUpgradeCmd(ctx, plan.Binary, plan.Args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		errText := err.Error()
		if msg != "" {
			errText = fmt.Sprintf("%s: %s", errText, msg)
		}
		d.logger.Warn("agent CLI update failed", "agent", agent, "method", plan.Method, "err", errText)
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent:      a,
			State:      protocol.AgentUpdateFailed,
			OldVersion: oldVer,
			Method:     plan.Method,
			Error:      errText,
		})
		return
	}

	// Health check: the CLI must still run and report a version. One that doesn't is
	// broken, and the hub holds the rollout of this agent to other machines.
	newVer := probeAgentVersion(ctx, bin)
	if newVer == "" {
		errText := agent + " did not report a version after the update; it may be broken"
		d.logger.Warn("agent CLI update failed its health check", "agent", agent, "method", plan.Method, "from", oldVer)
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: a, State: protocol.AgentUpdateFailed, OldVersion: oldVer, Method: plan.Method, Error: errText,
		})
		return
	}
	state := protocol.AgentUpdateUpToDate
	if newVer != oldVer {
		state = protocol.AgentUpdateUpdated
	}
	d.logger.Info("agent CLI update finished", "agent", agent, "method", plan.Method, "from", oldVer, "to", newVer, "state", state)
	d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
		Agent:      a,
		State:      state,
		OldVersion: oldVer,
		NewVersion: newVer,
		Method:     plan.Method,
	})

	// Refresh machine facts so the hub records the updated tool version immediately.
	go func() {
		fctx, fcancel := context.WithTimeout(context.Background(), factsRefreshBudget)
		defer fcancel()
		facts := d.refreshFacts(fctx)
		d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
	}()
}

// agentUpdateSpec is how one coding agent's CLI is known to be installed and updated.
type agentUpdateSpec struct {
	// packages are the npm packages that install the CLI. A CLI found inside any other
	// package is not updated: Syre never installs a package it has not named here.
	packages []string
	// native is the CLI's own update command (its args); nil when it has none.
	native []string
	// selfManaged, when set, says the CLI keeps its own native install current, so Syre
	// leaves that install alone.
	selfManaged string
	// pkgMoved maps a package the CLI was published as before to the one it moved to:
	// the old one gets no new releases, so its install is reported, never upgraded.
	pkgMoved map[string]string
}

// agentUpdateSpecs are the agents whose CLIs Syre updates. An agent not listed here is
// never updated, whatever the hub asks.
//
// The packages and updaters of opencode, kiro and pi were read from their releases:
//   - opencode: npm opencode-ai (its bin is the platform binary, copied to
//     bin/opencode.exe), and `opencode upgrade`, which finds its own install method (curl,
//     npm, pnpm, bun, brew, choco or scoop).
//   - kiro: `kiro-cli update` (kiro.dev's CLI reference), which installs nothing and says
//     what to run when deb or rpm owns the install. kiro-cli is not on npm: the npm
//     package named kiro-cli is someone else's (its bin is kirox), so none is listed.
//   - pi: npm @earendil-works/pi-coding-agent, and `pi update --self`. Its name before 1.0,
//     @mariozechner/pi-coding-agent, is deprecated and stays at 0.73, so an install of it
//     is not updated (pkgMoved says what to install instead).
var agentUpdateSpecs = map[protocol.AgentCLI]agentUpdateSpec{
	protocol.AgentCLIClaude:   {packages: []string{"@anthropic-ai/claude-code"}, native: []string{"update"}},
	protocol.AgentCLICodex:    {packages: []string{"@openai/codex"}},
	protocol.AgentCLICopilot:  {packages: []string{"@github/copilot"}, selfManaged: "copilot updates itself the next time it starts"},
	protocol.AgentCLIGrok:     {selfManaged: "grok updates itself on its release channel (stable or 2.0)"},
	protocol.AgentCLIAgy:      {native: []string{"update"}},
	protocol.AgentCLIMuse:     {native: []string{"update"}},
	protocol.AgentCLIOpenCode: {packages: []string{"opencode-ai"}, native: []string{"upgrade"}},
	protocol.AgentCLIKiro:     {native: []string{"update"}},
	protocol.AgentCLIPi: {
		packages: []string{"@earendil-works/pi-coding-agent"},
		native:   []string{"update", "--self"},
		pkgMoved: map[string]string{"@mariozechner/pi-coding-agent": "@earendil-works/pi-coding-agent"},
	},
}

// DetectAgentUpgrade works out how agent's CLI (bin on PATH, resolved through links) was
// installed and returns the command that upgrades that same install, or a non-empty
// reason it is left alone. It only ever upgrades through the installer that owns the
// binary (Homebrew, mise, the npm prefix it lives in, or the CLI's own updater): it never
// installs a second copy somewhere else.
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

	// 4. The CLI's own updater, for a native install.
	if spec.selfManaged != "" {
		return AgentUpgradePlan{}, spec.selfManaged
	}
	if spec.native != nil {
		return AgentUpgradePlan{Method: protocol.AgentUpdateNative, Binary: bin, Args: slices.Clone(spec.native)}, ""
	}
	return AgentUpgradePlan{}, fmt.Sprintf("could not determine how %s (%s) is installed for automatic upgrades", agent, resolved)
}

// nodePackageUpgrade upgrades pkg in the package manager prefix that holds nodePath.
func nodePackageUpgrade(nodePath, pkg string) (AgentUpgradePlan, string) {
	low := strings.ToLower(nodePath)
	switch {
	case strings.Contains(low, "/pnpm/") || strings.Contains(low, "/.pnpm/"):
		if p, ok := drivers.FindBinary("pnpm"); ok {
			return AgentUpgradePlan{Method: protocol.AgentUpdatePNPM, Binary: p, Args: []string{"add", "-g", pkg + "@latest"}}, ""
		}
		return AgentUpgradePlan{}, pkg + " was installed with pnpm, which is not on PATH"
	case strings.Contains(low, "/.bun/"):
		if b, ok := drivers.FindBinary("bun"); ok {
			return AgentUpgradePlan{Method: protocol.AgentUpdateBun, Binary: b, Args: []string{"add", "-g", pkg + "@latest"}}, ""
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
	return AgentUpgradePlan{Method: protocol.AgentUpdateNPM, Binary: npm, Args: append(args, pkg+"@latest")}, ""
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
		if kind == "Caskroom" {
			return AgentUpgradePlan{Method: protocol.AgentUpdateHomebrew, Binary: brew, Args: []string{"upgrade", "--cask", name}}, true
		}
		return AgentUpgradePlan{Method: protocol.AgentUpdateHomebrew, Binary: brew, Args: []string{"upgrade", name}}, true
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
	return AgentUpgradePlan{Method: protocol.AgentUpdateMise, Binary: mise, Args: []string{"upgrade", name}}, true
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
