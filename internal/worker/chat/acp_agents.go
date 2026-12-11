package chat

// Per-agent adapters for the ACP engine: launch argv, approval-mode mapping,
// model fallbacks and the session files a probe leaves behind.
//
// Verified on macOS (2026-11-23) against grok 1.0.92, agy 1.5.14 and copilot 1.0.114
// with initialize + session/new + set_mode/set_model/set_config_option/session/close (no
// prompts). cursor-agent is gone: grok 2.0 (Grok Build) replaced it.

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// acpApproval maps one Syre approval mode to the agent's own controls.
type acpApproval struct {
	Mode protocol.AgentApprovalMode
	// ACPMode is applied with session/set_mode ("" = leave the session's mode alone).
	ACPMode string
	// Config values are applied with session/set_config_option (configId → value).
	Config map[string]string
	// Launch marks modes that need launch flags (see acpAdapter.argv); changing to or
	// from such a mode restarts the process and resumes the session.
	Launch bool
}

type acpLaunch struct {
	Approval protocol.ApprovalMode
	Model    string // only for agents that take the model at launch (copilot)
	Effort   string // only for agents that take the effort at launch (copilot)
	// MCPConfig is the private file holding Syre's MCP servers for agents that take
	// them at launch (see acpAdapter.launchMCP); "" = they go in session/new.
	MCPConfig string
	// PluginDir is syred's skill plugin folder (skills.go) for agents that take it as a
	// launch flag (copilot: --plugin-dir); "" = none.
	PluginDir string
	// ToolTimeoutMS is the longest MCP tool-call wait Syre's servers ask for
	// (AgentMCPServer.ToolTimeoutSeconds), for agents that take it at launch (opencode:
	// experimental.mcp_timeout); 0 = none.
	ToolTimeoutMS int
	// FleetTools marks an Orchestrator chat where local shell/edit tools are disabled.
	FleetTools bool
}

type acpAdapter struct {
	Agent           string
	Label           string
	DefaultBinary   string
	Approvals       []acpApproval
	DefaultApproval protocol.ApprovalMode
	// argv builds the arguments after the binary.
	argv func(l acpLaunch) []string
	// launchEnv optionally returns extra environment overrides for one launch (e.g.
	// opencode's OPENCODE_CONFIG_CONTENT for per-session permission overrides).
	launchEnv func(l acpLaunch) map[string]string
	// LaunchModel means model/effort are launch flags (no set_model over ACP).
	LaunchModel bool
	// VersionArgs reads the CLI version when initialize does not report it.
	VersionArgs []string
	// sessionMeta is merged into the _meta of session/new, session/load and session/resume
	// for the given approval mode (grok: yoloMode / autoMode).
	sessionMeta func(approval protocol.ApprovalMode) map[string]any
	// FallbackModels is used when session/new lists no models.
	FallbackModels []protocol.AgentModel
	UsageNote      string
	// sessionPaths lists the files a session with this id/cwd leaves in the CLI's home.
	sessionPaths func(home string, env map[string]string, sessionID, cwd string) []string
	// deleteSessionArgs is the CLI command that deletes a stored session, for a CLI that
	// keeps sessions in a database rather than files (opencode: `session delete <id>`).
	deleteSessionArgs func(sessionID string) []string
	// probePaths lists the folders a probe in cwd leaves in the CLI's home whatever its
	// session id (nil: none).
	probePaths func(home string, env map[string]string, cwd string) []string
	// statusCheck is an optional cheap CLI auth check (state, email, detail).
	statusCheck func(ctx context.Context, acct Account) (state protocol.AuthState, email, detail string)
	// usage is an optional plan-usage fetch (SYR-W1GXW): one vendor HTTP call or a short
	// CLI run. It runs only for a signed-in account, on its own schedule (acpUsageTTL),
	// apart from the heavy ACP handshake.
	usage func(ctx context.Context, acct Account) acpUsage
	// launchMCP, when set, renders Syre's MCP servers as a launch config file, which
	// argv gets as l.MCPConfig, and session/new gets no servers. Used where only
	// launch-configured servers honour a tool-call timeout (copilot).
	launchMCP func(servers []protocol.AgentMCPServer) ([]byte, error)
	// ForkMethod is the agent's own session-fork method when it doesn't advertise the
	// standard session/fork (grok: _x.ai/session/fork {sourceSessionId, sourceCwd,
	// newCwd} -> {newSessionId}).
	ForkMethod string
	// SkillsMeta means the agent loads syred's skill plugin folder for one session from
	// _meta.pluginDirs on session/new and session/load (grok).
	SkillsMeta bool
	// jobs, when set, makes a session's tracker that reads background shells and
	// sub-agents from tool-call updates (copilot, whose ACP stream has no events of its
	// own for them: copilot_jobs.go).
	jobs func() acpJobTracker
}

func (a *acpAdapter) approval(id protocol.ApprovalMode) (acpApproval, bool) {
	if strings.TrimSpace(string(id)) == "" {
		id = a.DefaultApproval
	}
	norm, ok := protocol.KnownApprovalMode(string(id))
	if !ok {
		return acpApproval{}, false
	}
	for _, ap := range a.Approvals {
		if ap.Mode.ID == norm {
			return ap, true
		}
	}
	return acpApproval{}, false
}

// approvalForACPMode maps an agent-reported mode back to a Syre approval id, keeping
// the current one when it already maps to that mode or when current is a launch-level
// full-access mode (so an agent reporting "default" under --dangerously-skip-permissions
// never downgrades Full access).
func (a *acpAdapter) approvalForACPMode(mode string, current protocol.ApprovalMode) protocol.ApprovalMode {
	if cur, ok := a.approval(current); ok && (cur.ACPMode == mode || (cur.Launch && cur.ACPMode == "")) {
		return cur.Mode.ID
	}
	for _, ap := range a.Approvals {
		if ap.ACPMode == mode && !ap.Launch {
			return ap.Mode.ID
		}
	}
	return ""
}

func (a *acpAdapter) modes() []protocol.AgentApprovalMode {
	out := make([]protocol.AgentApprovalMode, 0, len(a.Approvals))
	for _, ap := range a.Approvals {
		out = append(out, ap.Mode)
	}
	return out
}

func mode(id protocol.ApprovalMode, label, desc string, risk int, icon protocol.ApprovalIcon) protocol.AgentApprovalMode {
	return protocol.AgentApprovalMode{ID: id, Label: label, Description: desc, Risk: risk, Icon: icon}
}

// acpAdapters is the registry of ACP agents.
var acpAdapters = map[string]*acpAdapter{
	"grok":     grokAdapter,
	"agy":      agyAdapter,
	"copilot":  copilotAdapter,
	"muse":     museAdapter,
	"opencode": opencodeAdapter,
	"kiro":     kiroAdapter,
}

// ACPAgents lists the agent names the ACP engine serves.
func ACPAgents() []string { return []string{"grok", "agy", "copilot", "muse", "opencode", "kiro"} }

// grok: `grok agent stdio` (`grok agent --always-approve stdio` for always-approve).
//
// grok's ACP session/new advertises no modes; session/set_mode accepts "default", "plan",
// "agent" and "ask" (anything else is "unknown mode id"), but only "plan" changes
// anything visible. The approval policy is the documented session _meta: yoloMode
// (always-approve) and autoMode (auto-review) on session/new, session/load and
// session/resume. grok has no accept-edits mode ("auto" is its nearest). The top-level
// --permission-mode flag is not honoured by `grok agent`.
//
//	plan            risk 0  set_mode plan, _meta {yoloMode:false, autoMode:false}
//	default (Ask)   risk 1  _meta {yoloMode:false, autoMode:false}
//	auto            risk 3  _meta {yoloMode:false, autoMode:true}
//	always-approve  risk 4  _meta {yoloMode:true} + `agent --always-approve`
//
// Because _meta only applies when a session is created or attached, changing the mode
// restarts the process and resumes the session (session/resume, no history replay).
// Caveat seen on the test host: ~/.grok/config.toml had [ui] permission_mode =
// "always-approve", and grok then wrote files without asking even with yoloMode:false
// (and with GROK_DEFAULT_PERMISSION_MODE=ask), so on such hosts "Ask" may not ask.
//
// Model and effort switch live: session/set_model and set_config_option
// "reasoning_effort" (efforts per model come from _meta.reasoningEfforts).
var grokAdapter = &acpAdapter{
	Agent: "grok", Label: "Grok", DefaultBinary: "grok", ForkMethod: "_x.ai/session/fork", SkillsMeta: true,
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration; no file edits or mutating commands.", 1, protocol.ApprovalIconEye), ACPMode: "plan", Launch: true},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks before file edits and commands.", 2, protocol.ApprovalIconShield), ACPMode: "default", Launch: true},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "Grok's built-in auto mode: approves routine actions and asks on risky ones.", 3, protocol.ApprovalIconShieldCheck), ACPMode: "default", Launch: true},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every tool request without asking.", 4, protocol.ApprovalIconShieldAlert), Launch: true},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	argv: func(l acpLaunch) []string {
		if protocol.IsFullAccessApproval(l.Approval) {
			return []string{"agent", "--always-approve", "stdio"}
		}
		return []string{"agent", "stdio"}
	},
	sessionMeta: func(approval protocol.ApprovalMode) map[string]any {
		switch protocol.NormalizeApprovalMode(approval) {
		case protocol.ApprovalModeFullAccess:
			return map[string]any{"yoloMode": true}
		case protocol.ApprovalModePlan, protocol.ApprovalModeAsk:
			return map[string]any{"yoloMode": false, "autoMode": false}
		case protocol.ApprovalModeAuto:
		}
		return map[string]any{"yoloMode": false, "autoMode": true}
	},
	usage: grokUsage,
	sessionPaths: func(home string, env map[string]string, id, cwd string) []string {
		root := env["GROK_HOME"]
		if root == "" {
			root = filepath.Join(home, ".grok")
		}
		var out []string
		for _, c := range cwdVariants(cwd) {
			out = append(out, filepath.Join(root, "sessions", GrokCwdDir(c), id))
		}
		out = append(out, grokHostSessionPaths(root, id)...)
		return append(out, grokProbePaths(root, cwd)...)
	},
	probePaths: func(home string, env map[string]string, cwd string) []string {
		root := env["GROK_HOME"]
		if root == "" {
			root = filepath.Join(home, ".grok")
		}
		return grokProbePaths(root, cwd)
	},
}

// grokProbePaths is grok's whole sessions/<cwd> folder (prompt_history.jsonl) for a
// probe's own scratch cwd, and grok 2.0's agent-host/projects/<cwd slug> folder.
func grokProbePaths(root, cwd string) []string {
	var out []string
	for _, c := range cwdVariants(cwd) {
		if strings.Contains(filepath.Base(c), acpProbePrefix) {
			out = append(out, filepath.Join(root, "sessions", GrokCwdDir(c)),
				filepath.Join(root, "agent-host", "projects", grokHostSlug(c)))
		}
	}
	return out
}

// grokHostSlug is grok 2.0's agent-host/projects folder name for a cwd (the Cursor agent
// host's encoding): path separators and drive colons become one '-', trimmed of edges
// (/private/var/tmp/x: private-var-tmp-x; C:\Users\x: C-Users-x).
func grokHostSlug(cwd string) string {
	var b strings.Builder
	b.Grow(len(cwd))
	prevDash := false
	for i := 0; i < len(cwd); i++ {
		c := cwd[i]
		if c == '/' || c == '\\' || c == ':' {
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
			continue
		}
		b.WriteByte(c)
		prevDash = false
	}
	return strings.Trim(b.String(), "-")
}

// grokHostSessionPaths lists what a grok 2.0 session (the unified channel's agent host)
// leaves under agent-host/: its sessions/<id> store, its lease and writer locks, its
// agent transcript dir, and the same for each sub-agent the transcript names.
func grokHostSessionPaths(root, id string) []string {
	host := filepath.Join(root, "agent-host")
	ids := []string{id}
	transcripts, _ := filepath.Glob(filepath.Join(host, "projects", "*", "agent-transcripts", id))
	for _, t := range transcripts {
		subs, _ := filepath.Glob(filepath.Join(t, "subagents", "*"))
		for _, s := range subs {
			if c := strings.TrimSuffix(filepath.Base(s), ".jsonl"); safeSessionID.MatchString(c) && !slices.Contains(ids, c) {
				ids = append(ids, c)
			}
		}
	}
	out := append([]string(nil), transcripts...)
	for _, i := range ids {
		out = append(out, filepath.Join(host, "sessions", i),
			filepath.Join(host, "session-leases", i+".lock"),
			filepath.Join(host, "session-writers", i+".lock"))
	}
	return out
}

// agy: `agy acp [--dangerously-skip-permissions]`.
//
// agy's ACP modes (session/set_mode): default, accept-edits, auto, plan.
//
//	plan              risk 0  set_mode plan
//	default           risk 1  set_mode default (ask before edits and commands)
//	accept-edits      risk 2  set_mode accept-edits
//	auto              risk 3  set_mode auto (edits + safe commands; asks before irreversible ones)
//	skip-permissions  risk 4  launch --dangerously-skip-permissions
//
// Models carry the effort in the id (gemini-4-neon-high); set_model on the variant.
// opts.SystemPrompt goes to session/new _meta.antigravity.systemPrompt.append.
var agyAdapter = &acpAdapter{
	Agent: "agy", Label: "Antigravity", DefaultBinary: "agy",
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration; no file edits or mutating commands.", 1, protocol.ApprovalIconEye), ACPMode: "plan"},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks before file edits and commands.", 2, protocol.ApprovalIconShield), ACPMode: "default"},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "Antigravity's built-in auto mode: approves routine actions and asks on risky ones.", 3, protocol.ApprovalIconShieldCheck), ACPMode: "auto"},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every tool request without asking (--dangerously-skip-permissions).", 4, protocol.ApprovalIconShieldAlert), Launch: true},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	argv: func(l acpLaunch) []string {
		if protocol.IsFullAccessApproval(l.Approval) {
			return []string{"acp", "--dangerously-skip-permissions"}
		}
		return []string{"acp"}
	},
	usage: agyUsage,
	sessionPaths: func(home string, _ map[string]string, id, _ string) []string {
		base := filepath.Join(home, ".gemini", "antigravity-cli")
		db := filepath.Join(base, "conversations", id+".db")
		return []string{db, db + "-wal", db + "-shm", filepath.Join(base, "brain", id), filepath.Join(base, "annotations", id+".pbtxt")}
	},
}

const copilotModeURL = "https://agentclientprotocol.com/protocol/session-modes#"

// copilot: `copilot --acp [--model M] [--reasoning-effort E]`.
//
// copilot's ACP modes (session/set_mode, also config option "mode") are URLs ending in
// #agent, #plan, #autopilot; config option "allow_all" (on/off) auto-approves tools.
//
//	plan       risk 0  set_mode #plan, allow_all off
//	agent      risk 1  set_mode #agent, allow_all off (asks for tools, paths, URLs)
//	allow-all  risk 4  set_mode #agent, allow_all on (never asks)
//	autopilot  risk 4  set_mode #autopilot (enables allow-all, runs to completion)
//
// session/new lists no models, so the model and effort are launch flags (verified not to
// persist to ~/.copilot/config.json); changing them restarts with session/load.
//
// MCP servers given in session/new get a fixed tool-call timeout of about 180 s (copilot
// 1.0.117; extra fields on the entry are ignored), which would end ask_user long before
// the user answers. Servers from --additional-mcp-config honour their "timeout" (ms), so
// Syre's servers go there, in a private file (the headers carry bearer tokens).
var copilotAdapter = &acpAdapter{
	Agent: "copilot", Label: "Copilot", DefaultBinary: "copilot",
	usage: copilotUsage,
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration; no file edits or mutating commands.", 1, protocol.ApprovalIconEye), ACPMode: copilotModeURL + "plan", Config: map[string]string{"allow_all": "off"}},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks before file edits and commands.", 2, protocol.ApprovalIconShield), ACPMode: copilotModeURL + "agent", Config: map[string]string{"allow_all": "off"}},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "Copilot's built-in mode: approves routine workspace actions and asks on risky ones.", 3, protocol.ApprovalIconShieldCheck), ACPMode: copilotModeURL + "agent", Config: map[string]string{"allow_all": "off"}},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every tool, path and URL request without asking.", 4, protocol.ApprovalIconShieldAlert), ACPMode: copilotModeURL + "agent", Config: map[string]string{"allow_all": "on"}},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	LaunchModel:     true,
	argv: func(l acpLaunch) []string {
		out := []string{"--acp"}
		if l.Model != "" && l.Model != "auto" {
			out = append(out, "--model", l.Model)
		}
		if l.Effort != "" {
			out = append(out, "--reasoning-effort", l.Effort)
		}
		if l.MCPConfig != "" {
			out = append(out, "--additional-mcp-config", "@"+l.MCPConfig)
		}
		if l.PluginDir != "" {
			out = append(out, "--plugin-dir", l.PluginDir)
		}
		return out
	},
	launchMCP: copilotMCPConfig,
	jobs:      newCopilotACPJobs,
	FallbackModels: []protocol.AgentModel{{
		ID: "auto", DisplayName: "Auto", IsDefault: true,
		Description: "Copilot picks the model (the CLI lists no models headlessly).",
	}},
	sessionPaths: func(home string, env map[string]string, id, _ string) []string {
		root := env["COPILOT_HOME"]
		if root == "" {
			root = filepath.Join(home, ".copilot")
		}
		return []string{filepath.Join(root, "session-state", id)}
	},
}

// copilotMCPConfig renders MCP servers as copilot's --additional-mcp-config JSON (HTTP
// servers; "timeout" is the tool-call timeout in milliseconds).
func copilotMCPConfig(servers []protocol.AgentMCPServer) ([]byte, error) {
	type srv struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
		Tools   []string          `json:"tools"`
		Timeout int               `json:"timeout,omitzero"`
	}
	m := map[string]srv{}
	for _, s := range servers {
		m[s.Name] = srv{Type: "http", URL: s.URL, Headers: s.Headers, Tools: []string{"*"}, Timeout: s.ToolTimeoutSeconds * 1000}
	}
	return marshalLine(map[string]any{"mcpServers": m})
}

// muse: `muse acp` (Muse Code 1.4.25; ACP v1; it also speaks its own MSP via `muse serve`,
// which Syre does not use).
//
// muse's ACP modes (session/set_mode, also config option "mode"); the approval mode is a
// per-session choice, `muse acp` has no approval flag:
//
//	denyUnmatched   risk 0  refuse any action no permission rule covers
//	promptUnmatched risk 1  ask unless a permission rule covers the action
//	onRequest       risk 2  ask only when the action requires it (muse's default)
//	allowAll        risk 4  run every action without asking
//
// session/new lists no models member: the models are the "model" config option, switched
// with session/set_config_option (there is no session/set_model), and the one reasoning
// effort it offers is the "thought_level" option (see buildConfigCatalog).
var museAdapter = &acpAdapter{
	Agent: "muse", Label: "Muse", DefaultBinary: "muse",
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration; refuses unmatched actions.", 1, protocol.ApprovalIconEye), ACPMode: "denyUnmatched"},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks unless a permission rule covers the action.", 2, protocol.ApprovalIconShield), ACPMode: "promptUnmatched"},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "Muse's built-in mode: asks only when an action requires approval.", 3, protocol.ApprovalIconShieldCheck), ACPMode: "onRequest"},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every action without asking.", 4, protocol.ApprovalIconShieldAlert), ACPMode: "allowAll"},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	// --trust-workspace is required for muse acp to start session/new mcpServers (such as
	// Syre's ask_user and orchestrator tools) in workspaces the user has not previously trusted
	// in the TUI; sandbox and approval rules stay on and trust is not persisted.
	argv:        func(acpLaunch) []string { return []string{"acp", "--trust-workspace"} },
	usage:       museUsage,
	statusCheck: museStatus,
	sessionPaths: func(home string, env map[string]string, id, _ string) []string {
		root := filepath.Join(home, ".local", "share", "muse")
		if x := env["XDG_DATA_HOME"]; x != "" {
			root = filepath.Join(x, "muse")
		}
		// sessions/<yyyy>/<mm>/<dd>/<id> and the MSP view copy sessions/.msp-view-*/<id>.
		var out []string
		for _, pat := range []string{
			filepath.Join(root, "sessions", "*", "*", "*", id),
			filepath.Join(root, "sessions", ".msp-view-*", id),
		} {
			m, _ := filepath.Glob(pat)
			out = append(out, m...)
		}
		return out
	},
}

// museStatus reads the login from `muse usage --json` (no model turn). A signed-in account
// prints JSON on stdout (e.g. {"allowance":null,"reason":"no_allowance",...}); a signed-out
// one exits 1 with `muse usage: not logged in: run `muse login` first` on stderr.
func museStatus(ctx context.Context, acct Account) (state protocol.AuthState, email, detail string) {
	out, errOut, code, err := RunQuickBoth(ctx, "", cmp.Or(acct.Binary, "muse"), append(append([]string{}, acct.ArgsPrefix...), "usage", "--json"), acct.Env, 10*time.Second)
	if err != nil {
		return protocol.AuthUnknown, "", ""
	}
	return parseMuseStatus(out+"\n"+errOut, code)
}

func parseMuseStatus(out string, code int) (state protocol.AuthState, email, detail string) {
	var o struct {
		Reason string `json:"reason"`
		Hint   string `json:"hint"`
	}
	if i := strings.IndexByte(out, '{'); i >= 0 && unmarshal([]byte(out[i:]), &o) == nil {
		switch o.Reason {
		case "not_logged_in", "logged_out", "unauthenticated":
			return protocol.AuthLoggedOut, "", o.Hint
		}
		return protocol.AuthOK, "", ""
	}
	if low := strings.ToLower(out); code != 0 && (strings.Contains(low, "not logged in") || strings.Contains(low, "log in") || strings.Contains(low, "muse login")) {
		return protocol.AuthLoggedOut, "", ""
	}
	return protocol.AuthUnknown, "", ""
}

// byokProviderEnvKeys lists standard BYOK / local provider env vars recognized by
// multi-provider agents (opencode, pi).
var byokProviderEnvKeys = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN",
	"OPENAI_API_KEY", "OPENROUTER_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	"XAI_API_KEY", "DEEPSEEK_API_KEY", "GROQ_API_KEY", "FIREWORKS_API_KEY",
	"TOGETHER_API_KEY", "MISTRAL_API_KEY", "CEREBRAS_API_KEY", "AZURE_OPENAI_API_KEY",
	"AWS_ACCESS_KEY_ID", "AWS_PROFILE", "OLLAMA_HOST", "OPENCODE_API_KEY",
}

// hasBYOKEnv reports whether acct.Env or the daemon environment sets any BYOK provider key.
func hasBYOKEnv(env map[string]string) bool {
	for _, k := range byokProviderEnvKeys {
		if strings.TrimSpace(env[k]) != "" || strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// opencode: `opencode acp` (verified against OpenCode 1.19.6; ACP v1).
//
// session/new returns configOptions: "model" (provider/model) and "mode" ("build", "plan").
// Approval policy is enforced via OPENCODE_CONFIG_CONTENT (highest config precedence) so
// Syre never mutates ~/.config/opencode/opencode.json or the repo's opencode.json.
var opencodeAdapter = &acpAdapter{
	Agent: "opencode", Label: "OpenCode", DefaultBinary: "opencode",
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration; disallows all edit tools.", 1, protocol.ApprovalIconEye), ACPMode: "plan", Launch: true},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks before file edits and commands.", 2, protocol.ApprovalIconShield), ACPMode: "build", Launch: true},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "OpenCode's default permission rules: approves routine actions and asks on risky ones.", 3, protocol.ApprovalIconShieldCheck), ACPMode: "build", Launch: true},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every tool request without asking.", 4, protocol.ApprovalIconShieldAlert), ACPMode: "build", Launch: true},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	argv:            func(acpLaunch) []string { return []string{"acp"} },
	launchEnv:       opencodeLaunchEnv,
	statusCheck:     opencodeStatus,
	// OpenCode keeps sessions in <data>/opencode/opencode.db (1.19.6), and session/new
	// writes one before any prompt; `opencode session delete` removes it.
	deleteSessionArgs: func(id string) []string { return []string{"session", "delete", id} },
}

// opencodeLaunchEnv is the OPENCODE_CONFIG_CONTENT for one chat: the approval mode's
// permission rules, syred's skill folder as a skills.paths entry, so Syre's skills reach
// this session only (verified on 1.19.6 with `opencode debug skill`), and Syre's MCP
// tool-call wait as experimental.mcp_timeout. OpenCode 1.19.6 calls an MCP tool with
// the server's own timeout, else experimental.mcp_timeout, else the MCP SDK's 60 s, and
// a server from ACP session/new has no timeout of its own: without it, ask_user would
// fail after a minute.
func opencodeLaunchEnv(l acpLaunch) map[string]string {
	var perm, skills string
	if l.FleetTools {
		perm = drivers.OpenCodeDenyLocalPermission
	} else {
		switch protocol.NormalizeApprovalMode(l.Approval) {
		case protocol.ApprovalModeFullAccess:
			perm = drivers.OpenCodeFullAccessPermission
		case protocol.ApprovalModeAsk:
			perm = drivers.OpenCodeAskPermission
		case protocol.ApprovalModePlan, protocol.ApprovalModeAuto:
		}
	}
	if l.PluginDir != "" {
		dir := filepath.Join(l.PluginDir, "skills")
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			skills = dir
		}
	}
	if c := drivers.OpenCodeConfigContent(perm, skills, l.ToolTimeoutMS); c != "" {
		return map[string]string{"OPENCODE_CONFIG_CONTENT": c}
	}
	return nil
}

// opencodeStatus checks whether at least one provider credential or BYOK env var is configured.
func opencodeStatus(ctx context.Context, acct Account) (state protocol.AuthState, email, detail string) {
	if hasBYOKEnv(acct.Env) {
		return protocol.AuthOK, "", "API key configured"
	}
	out, errOut, _, err := RunQuickBoth(ctx, "", cmp.Or(acct.Binary, "opencode"), append(append([]string{}, acct.ArgsPrefix...), "auth", "list"), acct.Env, 10*time.Second)
	if err != nil {
		return protocol.AuthUnknown, "", ""
	}
	return parseOpenCodeStatus(out + "\n" + errOut)
}

func parseOpenCodeStatus(out string) (state protocol.AuthState, email, detail string) {
	low := strings.ToLower(out)
	if strings.Contains(low, "0 credentials") {
		return protocol.AuthLoggedOut, "", "No providers configured; run 'opencode auth login' or set a provider API key."
	}
	if strings.Contains(low, "credential") {
		return protocol.AuthOK, "", ""
	}
	return protocol.AuthUnknown, "", ""
}

// kiro: `kiro-cli acp --agent-engine v3 --workspace-trust trusted` (verified against kiro-cli 3.9.0).
//
// V3 uses standard ACP capabilities (session/set_config_option for "model", standard
// permission options[]). Full access is enforced deterministically by Syre's ACP client
// auto-approving permission requests (acp.go).
//
// A V3 session mode is an agent config (Kiro's ACP docs: session/set_mode "switches agent
// mode (e.g., different agent configs)"), so the modes are Kiro's built-in agents:
// kiro_planner (read-only tools, its TUI's Shift+Tab plan mode) and kiro_default. The
// names come from the 3.9.0 binary; the mode list a session reports could not be read
// without a Kiro sign-in, so applyApproval refuses, naming the mode, if a session does
// not offer one, rather than sending set_mode blind.
var kiroAdapter = &acpAdapter{
	Agent: "kiro", Label: "Kiro", DefaultBinary: "kiro-cli",
	Approvals: []acpApproval{
		{Mode: mode(protocol.ApprovalModePlan, "Plan", "Read-only planning and exploration.", 1, protocol.ApprovalIconEye), ACPMode: "kiro_planner"},
		{Mode: mode(protocol.ApprovalModeAsk, "Ask", "Strict human gate: asks before file edits and commands.", 2, protocol.ApprovalIconShield), ACPMode: "kiro_default"},
		{Mode: mode(protocol.ApprovalModeAuto, "Auto", "Kiro's built-in mode: follows Kiro permissions and asks on risky actions.", 3, protocol.ApprovalIconShieldCheck), ACPMode: "kiro_default"},
		{Mode: mode(protocol.ApprovalModeFullAccess, "Full access", "Auto-approve every tool request without asking.", 4, protocol.ApprovalIconShieldAlert), ACPMode: "kiro_default"},
	},
	DefaultApproval: protocol.ApprovalModeAuto,
	argv: func(acpLaunch) []string {
		return []string{"acp", "--agent-engine", "v3", "--workspace-trust", "trusted"}
	},
	statusCheck: kiroStatus,
	sessionPaths: func(home string, env map[string]string, id, _ string) []string {
		root := env["KIRO_HOME"]
		if root == "" {
			root = filepath.Join(home, ".kiro")
		}
		return []string{filepath.Join(root, "sessions", "cli", id)}
	},
}

// kiroStatus checks `kiro-cli whoami --format json` (exit 1 + {"account":null} when logged out)
// and falls back to KIRO_API_KEY when set.
func kiroStatus(ctx context.Context, acct Account) (state protocol.AuthState, email, detail string) {
	if strings.TrimSpace(acct.Env["KIRO_API_KEY"]) != "" || strings.TrimSpace(os.Getenv("KIRO_API_KEY")) != "" {
		return protocol.AuthOK, "", "KIRO_API_KEY configured"
	}
	out, errOut, code, err := RunQuickBoth(ctx, "", cmp.Or(acct.Binary, "kiro-cli"), append(append([]string{}, acct.ArgsPrefix...), "whoami", "--format", "json"), acct.Env, 10*time.Second)
	if err != nil {
		return protocol.AuthUnknown, "", ""
	}
	return parseKiroStatus(out+"\n"+errOut, code)
}

func parseKiroStatus(out string, code int) (state protocol.AuthState, email, detail string) {
	var o struct {
		Account *struct {
			Email    string `json:"email"`
			Username string `json:"username"`
			Label    string `json:"label"`
		} `json:"account"`
	}
	if i := strings.IndexByte(out, '{'); i >= 0 && unmarshal([]byte(out[i:]), &o) == nil {
		if o.Account == nil {
			return protocol.AuthLoggedOut, "", "Not logged in; run 'kiro-cli login' or set KIRO_API_KEY."
		}
		return protocol.AuthOK, cmp.Or(o.Account.Email, o.Account.Username), o.Account.Label
	}
	if code != 0 {
		return protocol.AuthLoggedOut, "", ""
	}
	return protocol.AuthUnknown, "", ""
}

const acpProbePrefix = "syre-acp-probe-"

// cwdVariants returns cwd and its symlink-resolved form (/var/tmp vs /private/var/tmp).
// GrokCwdDir is the folder name grok gives a cwd under <home>/sessions: every byte
// but the RFC 3986 unreserved ones (A-Z a-z 0-9 - . _ ~) percent-encoded, so a
// Windows cwd C:\x is C%3A%5Cx (url.PathEscape would keep the colon).
func GrokCwdDir(cwd string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(cwd); i++ {
		c := cwd[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

func cwdVariants(cwd string) []string {
	out := []string{cwd}
	if r, err := filepath.EvalSymlinks(cwd); err == nil && r != cwd {
		out = append(out, r)
	}
	return out
}

var safeSessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{3,127}$`)

// removeSessionFiles deletes what a (probe) session left in the CLI's home. Only paths
// derived from the exact session id (and the probe's own scratch cwd) are touched.
func (a *acpAdapter) removeSessionFiles(acct Account, sessionID, cwd string) []string {
	if a.sessionPaths == nil || !safeSessionID.MatchString(sessionID) || strings.Contains(sessionID, "..") {
		return nil
	}
	home := acct.Env["HOME"]
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = h
	}
	var removed []string
	for _, p := range a.sessionPaths(home, acct.Env, sessionID, cwd) {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if os.RemoveAll(p) == nil {
			removed = append(removed, p)
			// Drop a per-cwd parent the session created (grok sessions/<cwd>/).
			parent := filepath.Dir(p)
			if strings.Contains(parent, GrokCwdDir(acpProbePrefix)) || strings.Contains(parent, acpProbePrefix) {
				_ = os.Remove(parent)
			}
		}
	}
	return removed
}

// deleteSession runs the CLI's own delete for a (probe) session it keeps in a database.
func (a *acpAdapter) deleteSession(ctx context.Context, acct Account, sessionID, cwd string) error {
	if a.deleteSessionArgs == nil || !safeSessionID.MatchString(sessionID) || strings.Contains(sessionID, "..") {
		return nil
	}
	args := append(append([]string{}, acct.ArgsPrefix...), a.deleteSessionArgs(sessionID)...)
	_, errOut, code, err := RunQuickBoth(ctx, cwd, cmp.Or(acct.Binary, a.DefaultBinary), args, acct.Env, 30*time.Second)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("%s session delete exited %d: %s", a.Agent, code, strings.TrimSpace(errOut))
	}
	return nil
}

func (a *acpAdapter) String() string { return fmt.Sprintf("acp(%s)", a.Agent) }
