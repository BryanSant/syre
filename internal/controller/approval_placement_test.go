package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestAccountSupportsApprovalMode(t *testing.T) {
	t.Parallel()
	pi := protocol.AgentAccount{ID: "pi-1", Agent: "pi", Approvals: []protocol.AgentApprovalMode{
		{ID: protocol.ApprovalModePlan}, {ID: protocol.ApprovalModeFullAccess},
	}}
	disabled := protocol.AgentAccount{ID: "x", Agent: "opencode", Approvals: []protocol.AgentApprovalMode{
		{ID: protocol.ApprovalModeAuto, Disabled: "needs a newer CLI"},
	}}
	cases := []struct {
		name string
		a    protocol.AgentAccount
		mode protocol.ApprovalMode
		want bool
	}{
		{"pi full access", pi, protocol.ApprovalModeFullAccess, true},
		{"pi plan", pi, protocol.ApprovalModePlan, true},
		{"pi auto", pi, protocol.ApprovalModeAuto, false},
		{"pi ask", pi, protocol.ApprovalModeAsk, false},
		{"any mode", pi, "", true},
		{"no catalog reported", protocol.AgentAccount{ID: "c"}, protocol.ApprovalModeAsk, true},
		{"a disabled mode", disabled, protocol.ApprovalModeAuto, false},
		{"an agent's own mode ids", protocol.AgentAccount{ID: "c", Approvals: []protocol.AgentApprovalMode{{ID: "default"}, {ID: "plan"}}}, protocol.ApprovalModeFullAccess, true},
		{"canonical, by any case", protocol.AgentAccount{ID: "c", Approvals: []protocol.AgentApprovalMode{{ID: "Full-Access"}}}, protocol.ApprovalModeFullAccess, true},
	}
	for _, tc := range cases {
		if got := accountSupportsApprovalMode(tc.a, tc.mode); got != tc.want {
			t.Errorf("%s: accountSupportsApprovalMode = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPlacementSkipsAccountsThatCantEnforceTheApprovalMode: a machine whose only pi
// account has Plan and Full access takes Full access work, and never Auto or Ask work,
// whoever dispatched it (unlike an exhausted account, which a person's work may still
// use as a last resort): running there would change what the agent may do.
func TestPlacementSkipsAccountsThatCantEnforceTheApprovalMode(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	pi := protocol.AgentAccount{ID: "pi", Agent: "pi", IsDefault: true, ChatSupported: true,
		Auth:            protocol.AgentAuthStatus{State: protocol.AuthOK},
		Approvals:       []protocol.AgentApprovalMode{{ID: protocol.ApprovalModePlan}, {ID: protocol.ApprovalModeFullAccess}},
		DefaultApproval: protocol.ApprovalModeFullAccess}
	addAccountSubscriptions(t, th.h, pi)
	info := testWorkerInfo("w1", "box")
	info.Agents = []string{"pi"}
	info.ChatAgents = []string{"pi"}
	fw := th.connectWorker(t, info, nil, "w1")
	fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{pi}})
	waitFor(t, 3*time.Second, "accounts stored", func() bool {
		a, ok := findAccount(th.h.subscriptions.WorkerAccounts(t.Context(), "w1"), "pi", "pi")
		return ok && len(a.Approvals) == 2
	})

	cases := []struct {
		name   string
		ctx    context.Context
		mode   protocol.ApprovalMode
		placed bool
	}{
		{"orchestrator, auto", orchestratorCtx("orch"), protocol.ApprovalModeAuto, false},
		{"person, ask", userCtx(), protocol.ApprovalModeAsk, false},
		{"orchestrator, full access", orchestratorCtx("orch"), protocol.ApprovalModeFullAccess, true},
	}
	for _, tc := range cases {
		res, err := th.svc.DispatchTask(tc.ctx, fleetapi.DispatchRequest{Agent: "pi", RepoPath: "/tmp", Prompt: tc.name, ApprovalMode: tc.mode})
		if tc.placed {
			if err != nil || res.WorkerID != "w1" {
				t.Fatalf("%s: %+v %v; want it placed on w1", tc.name, res, err)
			}
			continue
		}
		if res.WorkerID != "" {
			t.Fatalf("%s: placed on %s; want no machine", tc.name, res.WorkerID)
		}
		if err == nil && res.Status != protocol.TaskStatusQueued {
			t.Fatalf("%s: %+v; want it queued or refused", tc.name, res)
		}
	}
}

func TestCreditsExhaustedReason(t *testing.T) {
	t.Parallel()
	a := protocol.AgentAccount{ID: "oc-1", Agent: "opencode", Label: "OpenCode"}
	u := protocol.AgentRateLimit{
		Window:      protocol.RateLimitWindowCredits,
		UsedPercent: 100,
		State:       protocol.RateLimitExhausted,
		BillingURL:  "https://openrouter.ai/settings/credits",
	}
	reason := exhaustedReason(a, u)
	if !strings.Contains(reason, "out of API credits") || !strings.Contains(reason, "openrouter.ai/settings/credits") {
		t.Fatalf("unexpected exhaustedReason: %q", reason)
	}
}
