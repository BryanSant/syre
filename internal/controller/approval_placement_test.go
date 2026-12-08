package controller

import (
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestApprovalModePlacementFilter(t *testing.T) {
	piAcct := protocol.AgentAccount{
		ID:    "pi-1",
		Agent: "pi",
		Label: "Pi",
		Approvals: []protocol.AgentApprovalMode{
			{ID: protocol.ApprovalModePlan, Label: "Plan", Risk: 1},
			{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Risk: 4},
		},
	}
	ocAcct := protocol.AgentAccount{
		ID:    "oc-1",
		Agent: "opencode",
		Label: "OpenCode",
		Approvals: []protocol.AgentApprovalMode{
			{ID: protocol.ApprovalModePlan, Label: "Plan", Risk: 1},
			{ID: protocol.ApprovalModeAsk, Label: "Ask", Risk: 2},
			{ID: protocol.ApprovalModeAuto, Label: "Auto", Risk: 3},
			{ID: protocol.ApprovalModeFullAccess, Label: "Full access", Risk: 4},
		},
	}

	if accountSupportsApprovalMode(piAcct, protocol.ApprovalModeAuto) {
		t.Fatal("Pi should not support Auto mode")
	}
	if accountSupportsApprovalMode(piAcct, protocol.ApprovalModeAsk) {
		t.Fatal("Pi should not support Ask mode")
	}
	if !accountSupportsApprovalMode(piAcct, protocol.ApprovalModePlan) || !accountSupportsApprovalMode(piAcct, protocol.ApprovalModeFullAccess) {
		t.Fatal("Pi should support Plan and Full access")
	}

	autoEligible := filterAccountsForApprovalMode([]protocol.AgentAccount{piAcct, ocAcct}, protocol.ApprovalModeAuto)
	if len(autoEligible) != 1 || autoEligible[0].ID != "oc-1" {
		t.Fatalf("filterAccountsForApprovalMode(auto) = %+v, want only oc-1", autoEligible)
	}

	fullEligible := filterAccountsForApprovalMode([]protocol.AgentAccount{piAcct, ocAcct}, protocol.ApprovalModeFullAccess)
	if len(fullEligible) != 2 {
		t.Fatalf("filterAccountsForApprovalMode(full-access) len = %d, want 2", len(fullEligible))
	}
}

func TestCreditsExhaustedReason(t *testing.T) {
	a := protocol.AgentAccount{ID: "oc-1", Agent: "opencode", Label: "OpenCode"}
	u := protocol.AgentRateLimit{
		Window:      "credits",
		UsedPercent: 100,
		State:       protocol.RateLimitExhausted,
		BillingURL:  "https://openrouter.ai/settings/credits",
	}
	reason := exhaustedReason(a, u)
	if !strings.Contains(reason, "out of API credits") || !strings.Contains(reason, "openrouter.ai/settings/credits") {
		t.Fatalf("unexpected exhaustedReason: %q", reason)
	}
}
