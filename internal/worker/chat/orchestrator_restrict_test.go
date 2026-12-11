package chat

import (
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestOrchestratorDisablesLocalToolsAcrossDrivers(t *testing.T) {
	// Whatever mode the chat was given, the daemon opens it in Ask.
	open := protocol.AgentChatOpen{FleetTools: true, ApprovalMode: protocol.ApprovalModeFullAccess, AutoApproveWorkdir: true}
	restrictOrchestrator(&open)
	if open.ApprovalMode != protocol.ApprovalModeAsk || open.AutoApproveWorkdir {
		t.Fatalf("orchestrator open = %+v, want Ask and no workdir auto-approval", open)
	}
	plain := protocol.AgentChatOpen{ApprovalMode: protocol.ApprovalModeFullAccess}
	if restrictOrchestrator(&plain); plain.ApprovalMode != protocol.ApprovalModeFullAccess {
		t.Fatal("a chat that is not an Orchestrator lost its approval mode")
	}

	// Claude: no tool that runs or writes, and never bypassPermissions.
	cs := &claudeSession{opts: open, mode: open.ApprovalMode}
	args, err := cs.argsLocked()
	if err != nil {
		t.Fatalf("claude argsLocked: %v", err)
	}
	if i := slices.Index(args, "--disallowedTools"); i < 0 || !strings.Contains(args[i+1], "Bash") || !strings.Contains(args[i+1], "PowerShell") {
		t.Fatalf("claude args do not remove the shell tools: %v", args)
	}
	if slices.Contains(args, "bypassPermissions") {
		t.Fatalf("claude orchestrator must not use bypassPermissions: %v", args)
	}

	// Pi: the read-only tools. Never --no-tools, which removes Syre's own tools too.
	ps := &piSession{opts: open, approval: open.ApprovalMode}
	pargs := ps.buildArgs("sess-1")
	if i := slices.Index(pargs, "--tools"); i < 0 || pargs[i+1] != piPlanTools || slices.Contains(pargs, "--no-tools") {
		t.Fatalf("pi orchestrator args = %v", pargs)
	}

	// OpenCode: OPENCODE_CONFIG_CONTENT denies bash/edit/write.
	env := opencodeLaunchEnv(acpLaunch{
		Approval:   protocol.ApprovalModeFullAccess,
		FleetTools: true,
	})
	cfg := env["OPENCODE_CONFIG_CONTENT"]
	if !strings.Contains(cfg, `"bash":"deny"`) || !strings.Contains(cfg, `"edit":"deny"`) {
		t.Fatalf("opencode orchestrator env did not deny local tools: %q", cfg)
	}

	// ACP: launched with Ask's flags, never Full access's.
	for _, ad := range []*acpAdapter{grokAdapter, agyAdapter} {
		as := &acpSession{ad: ad, opts: open, approval: open.ApprovalMode}
		if got := as.launchApprovalLocked(); got == protocol.ApprovalModeFullAccess {
			t.Fatalf("%s orchestrator launchApprovalLocked = %q", ad.Label, got)
		}
	}
	if got := pickRejectOption([]protocol.AgentElicitationOption{{ID: "a", Kind: protocol.OptionAllowOnce}, {ID: "ra", Kind: protocol.OptionRejectAlways}, {ID: "r", Kind: protocol.OptionRejectOnce}}); got != "r" {
		t.Fatalf("pickRejectOption = %q, want the reject-once option", got)
	}
}
