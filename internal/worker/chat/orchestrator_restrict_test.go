package chat

import (
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestOrchestratorDisablesLocalToolsAcrossDrivers(t *testing.T) {
	// Claude: --disallowedTools and non-bypass permission mode.
	cs := &claudeSession{
		opts: protocol.AgentChatOpen{FleetTools: true},
		mode: protocol.ApprovalModeFullAccess,
	}
	args, err := cs.argsLocked()
	if err != nil {
		t.Fatalf("claude argsLocked: %v", err)
	}
	if !slices.Contains(args, "--disallowedTools") {
		t.Fatalf("claude args missing --disallowedTools: %v", args)
	}
	if slices.Contains(args, "bypassPermissions") {
		t.Fatalf("claude orchestrator must not use bypassPermissions: %v", args)
	}

	// Pi: --no-tools when FleetTools is true.
	ps := &piSession{
		opts:     protocol.AgentChatOpen{FleetTools: true},
		approval: protocol.ApprovalModeFullAccess,
	}
	pargs := ps.buildArgs("sess-1")
	if !slices.Contains(pargs, "--no-tools") {
		t.Fatalf("pi orchestrator args missing --no-tools: %v", pargs)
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

	// ACP launchApprovalLocked: never returns FullAccess for Orchestrator chats.
	for _, ad := range []*acpAdapter{grokAdapter, agyAdapter} {
		as := &acpSession{
			ad:       ad,
			opts:     protocol.AgentChatOpen{FleetTools: true},
			approval: protocol.ApprovalModeFullAccess,
		}
		if got := as.launchApprovalLocked(); got == protocol.ApprovalModeFullAccess {
			t.Fatalf("%s orchestrator launchApprovalLocked = %q, must not be full_access", ad.Label, got)
		}
	}
}
