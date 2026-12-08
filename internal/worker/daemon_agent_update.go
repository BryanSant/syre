package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

const agentUpdateTimeout = 5 * time.Minute

// agentUpdater tracks in-flight coding-agent CLI upgrades on this daemon (at most one
// concurrent upgrade per agent).
type agentUpdater struct {
	mu      sync.Mutex
	running map[string]bool
}

// AgentUpgradePlan describes the deterministic command to upgrade one coding agent CLI.
type AgentUpgradePlan struct {
	Method string
	Binary string
	Args   []string
}

// runAgentUpgradeCmd is replaced in unit tests.
var runAgentUpgradeCmd = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return executil.ProbeCombined(ctx, agentUpdateTimeout, bin, args...)
}

// probeAgentVersion is replaced in unit tests.
var probeAgentVersion = func(ctx context.Context, bin string) string {
	out, err := executil.ProbeCombined(ctx, 15*time.Second, bin, "--version")
	if err != nil && len(out) == 0 {
		return ""
	}
	return extractVersion(string(out))
}

func (d *Daemon) handleAgentUpdateMessage(env protocol.Envelope) bool {
	if env.Type != protocol.MsgWorkerAgentUpdate {
		return false
	}
	req, err := protocol.DecodePayload[protocol.WorkerAgentUpdate](env)
	if err != nil {
		return true
	}
	d.startAgentUpdate(req)
	return true
}

func (d *Daemon) startAgentUpdate(req protocol.WorkerAgentUpdate) {
	agent := strings.ToLower(strings.TrimSpace(req.Agent))
	if agent == "" {
		return
	}
	d.agentUpd.mu.Lock()
	if d.agentUpd.running == nil {
		d.agentUpd.running = map[string]bool{}
	}
	if d.agentUpd.running[agent] {
		d.agentUpd.mu.Unlock()
		return
	}
	d.agentUpd.running[agent] = true
	d.agentUpd.mu.Unlock()

	go func() {
		defer func() {
			d.agentUpd.mu.Lock()
			delete(d.agentUpd.running, agent)
			d.agentUpd.mu.Unlock()
		}()
		d.runAgentUpdate(agent, req)
	}()
}

func (d *Daemon) sendAgentUpdateStatus(st protocol.WorkerAgentUpdateStatus) {
	d.sendJSON(protocol.MsgWorkerAgentUpdateStatus, st)
}

func (d *Daemon) runAgentUpdate(agent string, req protocol.WorkerAgentUpdate) {
	bin, ok := drivers.FindBinary(agent)
	if !ok {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: agent,
			State: protocol.AgentUpdateUnsupported,
			Error: agent + " is not installed on this machine",
		})
		return
	}
	resolved := bin
	if r, err := filepath.EvalSymlinks(bin); err == nil && r != "" {
		resolved = r
	}
	plan, reason := DetectAgentUpgrade(agent, bin, resolved)
	if reason != "" {
		d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
			Agent: agent,
			State: protocol.AgentUpdateUnsupported,
			Error: reason,
		})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), agentUpdateTimeout)
	defer cancel()

	oldVer := probeAgentVersion(ctx, bin)
	d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
		Agent:      agent,
		State:      protocol.AgentUpdateUpdating,
		OldVersion: oldVer,
		Method:     plan.Method,
	})

	if req.Force {
		grace := time.Duration(req.GraceSeconds) * time.Second
		if grace <= 0 {
			grace = defaultUpdateGrace
		}
		d.drainAgentSessions(agent, grace)
	}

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
			Agent:      agent,
			State:      protocol.AgentUpdateFailed,
			OldVersion: oldVer,
			Method:     plan.Method,
			Error:      errText,
		})
		return
	}

	newVer := probeAgentVersion(ctx, bin)
	state := protocol.AgentUpdateUpToDate
	if newVer != "" && newVer != oldVer {
		state = protocol.AgentUpdateUpdated
	}
	d.logger.Info("agent CLI update finished", "agent", agent, "method", plan.Method, "from", oldVer, "to", newVer, "state", state)
	d.sendAgentUpdateStatus(protocol.WorkerAgentUpdateStatus{
		Agent:      agent,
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

// drainAgentSessions gracefully stops active chats and tasks belonging ONLY to agent.
func (d *Daemon) drainAgentSessions(agent string, grace time.Duration) {
	if d.chat != nil {
		var wg sync.WaitGroup
		for _, c := range d.chat.Chats() {
			if !strings.EqualFold(c.Agent, agent) {
				continue
			}
			if c.Open || c.TurnActive {
				chatID := c.ChatID
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), grace+10*time.Second)
					defer cancel()
					_ = d.chat.CloseChatWait(ctx, chatID, true, grace)
				})
			}
		}
		wg.Wait()
	}
	if d.runner != nil {
		d.runner.StopAgentTasks(agent, grace)
	}
}

// DetectAgentUpgrade inspects how agent's binary was installed and returns the command to
// upgrade it (or a non-empty unsupported reason).
func DetectAgentUpgrade(agent, bin, resolved string) (AgentUpgradePlan, string) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	slash := filepath.ToSlash(resolved)
	low := strings.ToLower(slash)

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

	// 3. Node package managers (npm / pnpm / bun) via node_modules/<pkg>.
	if pkg := extractNodePackageName(slash); pkg != "" {
		switch {
		case strings.Contains(low, "/pnpm/") || strings.Contains(low, "/.pnpm/"):
			if p, ok := drivers.FindBinary("pnpm"); ok {
				return AgentUpgradePlan{Method: "pnpm", Binary: p, Args: []string{"add", "-g", pkg + "@latest"}}, ""
			}
		case strings.Contains(low, "/.bun/"):
			if b, ok := drivers.FindBinary("bun"); ok {
				return AgentUpgradePlan{Method: "bun", Binary: b, Args: []string{"add", "-g", pkg + "@latest"}}, ""
			}
		}
		if n, ok := drivers.FindBinary("npm"); ok {
			return AgentUpgradePlan{Method: "npm", Binary: n, Args: []string{"install", "-g", pkg + "@latest"}}, ""
		}
	}

	// 4. Native self-updaters per agent CLI.
	switch agent {
	case "claude":
		return AgentUpgradePlan{Method: "native", Binary: bin, Args: []string{"update"}}, ""
	case "agy":
		return AgentUpgradePlan{Method: "native", Binary: bin, Args: []string{"update"}}, ""
	case "muse":
		return AgentUpgradePlan{Method: "native", Binary: bin, Args: []string{"update"}}, ""
	case "codex":
		if n, ok := drivers.FindBinary("npm"); ok {
			return AgentUpgradePlan{Method: "npm", Binary: n, Args: []string{"install", "-g", "@openai/codex@latest"}}, ""
		}
	case "copilot":
		if strings.Contains(low, "gh-copilot") {
			if gh, ok := drivers.FindBinary("gh"); ok {
				return AgentUpgradePlan{Method: "gh", Binary: gh, Args: []string{"extension", "upgrade", "gh-copilot"}}, ""
			}
		}
		if n, ok := drivers.FindBinary("npm"); ok {
			return AgentUpgradePlan{Method: "npm", Binary: n, Args: []string{"install", "-g", "@github/copilot@latest"}}, ""
		}
	case "grok":
		if n, ok := drivers.FindBinary("npm"); ok {
			return AgentUpgradePlan{Method: "npm", Binary: n, Args: []string{"install", "-g", "@xai-org/grok-cli@latest"}}, ""
		}
	}

	return AgentUpgradePlan{}, fmt.Sprintf("could not determine how %s (%s) is installed for automatic upgrades", agent, resolved)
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
			return AgentUpgradePlan{Method: "Homebrew", Binary: brew, Args: []string{"upgrade", "--cask", name}}, true
		}
		return AgentUpgradePlan{Method: "Homebrew", Binary: brew, Args: []string{"upgrade", name}}, true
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
	return AgentUpgradePlan{Method: "mise", Binary: mise, Args: []string{"upgrade", name}}, true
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
