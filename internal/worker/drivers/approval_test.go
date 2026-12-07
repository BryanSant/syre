package drivers

import (
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// flagsBeforePrompt returns argv up to the prompt terminator, minus session-id flags
// (random per task).
func flagsBeforePrompt(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-p" || strings.HasPrefix(a, "--single=") || strings.HasPrefix(a, "--print") || strings.HasPrefix(a, "--prompt=") {
			break
		}
		if a == "--session-id" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--session-id=") || strings.HasPrefix(a, "--resume=") {
			continue
		}
		if a == "exec" {
			continue
		}
		out = append(out, a)
	}
	return out
}

func TestLaunchOptionsApprovalAndEffortArgv(t *testing.T) {
	full, sandboxed := protocol.PermissionFullAccess, protocol.PermissionSandboxed
	cases := []struct {
		name string
		drv  AgentDriver
		opts LaunchOptions
		want []string
	}{
		// claude
		{"claude plan", &ClaudeDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, PermissionMode: full}, []string{"--permission-mode", "plan"}},
		{"claude ask", &ClaudeDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, PermissionMode: full}, []string{"--permission-mode", "default"}},
		{"claude auto+effort", &ClaudeDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, Effort: "high", PermissionMode: full}, []string{"--permission-mode", "auto", "--effort", "high"}},
		{"claude full-access", &ClaudeDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, PermissionMode: full}, []string{"--permission-mode", "bypassPermissions"}},
		{"claude fallback full", &ClaudeDriver{}, LaunchOptions{PermissionMode: full}, []string{"--dangerously-skip-permissions"}},
		{"claude unknown mode falls back", &ClaudeDriver{}, LaunchOptions{ApprovalMode: "weird; rm", PermissionMode: full}, []string{"--dangerously-skip-permissions"}},
		// grok
		{"grok plan full", &GrokDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, Effort: "low", PermissionMode: full}, []string{"--permission-mode", "plan", "--trust", "--reasoning-effort", "low"}},
		{"grok ask sandboxed", &GrokDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, PermissionMode: sandboxed}, []string{"--permission-mode", "default", "--sandbox", "workspace"}},
		{"grok auto sandboxed", &GrokDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, PermissionMode: sandboxed}, []string{"--permission-mode", "auto", "--sandbox", "workspace"}},
		{"grok full-access", &GrokDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, PermissionMode: full}, []string{"--permission-mode", "bypassPermissions", "--trust"}},
		{"grok fallback full", &GrokDriver{}, LaunchOptions{PermissionMode: full}, []string{"--always-approve", "--trust"}},
		// codex
		{"codex plan exec", &CodexDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, Effort: "xhigh", PermissionMode: full}, []string{"-c", `approval_policy="on-request"`, "--sandbox", "read-only", "-c", `model_reasoning_effort="xhigh"`}},
		{"codex ask interactive", &CodexDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, Mode: protocol.TaskModeInteractive, PermissionMode: sandboxed}, []string{"--ask-for-approval", "untrusted", "--sandbox", "workspace-write"}},
		{"codex auto interactive", &CodexDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, Mode: protocol.TaskModeInteractive, PermissionMode: sandboxed}, []string{"--ask-for-approval", "on-request", "--sandbox", "workspace-write"}},
		{"codex full-access", &CodexDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, PermissionMode: full}, []string{"--dangerously-bypass-approvals-and-sandbox"}},
		{"codex fallback sandboxed", &CodexDriver{}, LaunchOptions{PermissionMode: sandboxed}, []string{"--sandbox", "workspace-write"}},
		// agy
		{"agy plan sandboxed", &AgyDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, PermissionMode: sandboxed}, []string{"--mode=plan", "--sandbox"}},
		{"agy ask full", &AgyDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, PermissionMode: full}, nil},
		{"agy auto sandboxed", &AgyDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, Effort: "max", PermissionMode: sandboxed}, []string{"--mode=auto", "--sandbox", "--effort=max"}},
		{"agy full-access", &AgyDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, PermissionMode: full}, []string{"--dangerously-skip-permissions"}},
		{"agy fallback full", &AgyDriver{}, LaunchOptions{PermissionMode: full}, []string{"--dangerously-skip-permissions"}},
		// copilot
		{"copilot plan", &CopilotDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, Effort: "medium", PermissionMode: full}, []string{"--mode=plan", "--reasoning-effort=medium"}},
		{"copilot ask sandboxed", &CopilotDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, PermissionMode: sandboxed}, []string{"--mode=interactive", "--sandbox"}},
		{"copilot auto sandboxed", &CopilotDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, PermissionMode: sandboxed}, []string{"--mode=interactive", "--sandbox"}},
		{"copilot full-access", &CopilotDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, PermissionMode: full}, []string{"--allow-all"}},
		// muse
		{"muse full-access", &MuseDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeFullAccess, Effort: "high", PermissionMode: sandboxed}, []string{"--yolo", "--reasoning-effort", "high"}},
		{"muse auto full", &MuseDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAuto, PermissionMode: full}, []string{"--approval-mode", "on-request", "--disable-sandbox"}},
		{"muse ask sandboxed", &MuseDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModeAsk, PermissionMode: sandboxed}, []string{"--approval-mode", "untrusted"}},
		{"muse plan sandboxed", &MuseDriver{}, LaunchOptions{ApprovalMode: protocol.ApprovalModePlan, PermissionMode: sandboxed}, []string{"--approval-mode", "never"}},
		{"muse fallback full", &MuseDriver{}, LaunchOptions{PermissionMode: full}, []string{"--yolo"}},
		{"muse fallback sandboxed oneshot", &MuseDriver{}, LaunchOptions{PermissionMode: sandboxed}, []string{"--approval-mode", "never"}},
		{"muse fallback sandboxed interactive", &MuseDriver{}, LaunchOptions{Mode: protocol.TaskModeInteractive, PermissionMode: sandboxed}, nil},
	}
	for _, c := range cases {
		c.opts.TaskID = "t-" + strings.ReplaceAll(c.name, " ", "-")
		c.opts.Prompt = "hello"
		if c.opts.Mode == "" {
			c.opts.Mode = protocol.TaskModeOneshot
		}
		spec := c.drv.BuildCommand(c.opts)
		if got := flagsBeforePrompt(spec.Args); !slices.Equal(got, c.want) {
			t.Errorf("%s: flags = %q, want %q (argv %q)", c.name, got, c.want, spec.Args)
		}
	}
}

func TestLaunchOptionsAccountEnvPassedThrough(t *testing.T) {
	env := []string{"CLAUDE_CONFIG_DIR=/c2", "GROK_HOME=/g2"}
	for _, d := range []AgentDriver{&ClaudeDriver{}, &CodexDriver{}, &GrokDriver{}, &AgyDriver{}, &CopilotDriver{}, &MuseDriver{}} {
		spec := d.BuildCommand(LaunchOptions{TaskID: "t-env-" + d.Name(), Prompt: "x", Mode: protocol.TaskModeOneshot, Env: env, AccountID: "acct2"})
		for _, kv := range env {
			if !slices.Contains(spec.Env, kv) {
				t.Errorf("%s: account env %q missing from %q", d.Name(), kv, spec.Env)
			}
		}
	}
}

func TestApprovalModeFullAccess(t *testing.T) {
	for _, agent := range []string{"claude", "grok", "codex", "agy", "copilot", "muse", "x"} {
		if !ApprovalModeFullAccess(agent, protocol.ApprovalModeFullAccess) {
			t.Errorf("%s/%s should be full access", agent, protocol.ApprovalModeFullAccess)
		}
	}
	for _, c := range []struct {
		agent string
		mode  protocol.ApprovalMode
	}{
		{"claude", protocol.ApprovalModePlan},
		{"claude", protocol.ApprovalModeAsk},
		{"claude", protocol.ApprovalModeAuto},
		{"claude", ""},
		{"codex", protocol.ApprovalModeAuto},
		{"copilot", protocol.ApprovalModePlan},
		{"muse", protocol.ApprovalModeAsk},
	} {
		if ApprovalModeFullAccess(c.agent, c.mode) {
			t.Errorf("%s/%s should not be full access", c.agent, c.mode)
		}
	}
}
