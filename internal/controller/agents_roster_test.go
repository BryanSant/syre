package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

// The Orchestrator runs on the subscription crowned for it, with that subscription's
// own default model and effort; crowning another moves the live Orchestrator chat, and
// only one subscription has the crown.
func TestOrchestratorRunsOnItsCrownedSubscription(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	second := claudeAccount("claude2", false)
	second.Models = append(second.Models, protocol.AgentModel{ID: "sonnet", DisplayName: "Sonnet", DefaultEffort: "medium",
		Efforts: []protocol.AgentEffort{{ID: "low", Label: "Low"}, {ID: "medium", Label: "Medium"}}})
	cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), second)

	orchestrator := func() store.ChatSession {
		t.Helper()
		code, raw := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
		var c store.ChatSession
		if err := json.Unmarshal(raw, &c); err != nil || code != http.StatusOK {
			t.Fatalf("orchestrator chat: %d %s", code, raw)
		}
		return c
	}
	if c := orchestrator(); c.AccountID != "claude" || c.Model != "opus" {
		t.Fatalf("with no crown the first in the order runs it: %+v", c)
	}

	if code, raw := cs.api(t, http.MethodPatch, "/api/subscriptions/claude2", map[string]any{"default_model": "sonnet", "default_effort": "low"}); code != http.StatusOK {
		t.Fatalf("set defaults: %d %s", code, raw)
	}
	code, raw := cs.api(t, http.MethodPut, "/api/subscriptions/orchestrator", map[string]any{"id": "claude2"})
	var listed struct {
		Subscriptions []protocol.SubscriptionMeta `json:"subscriptions"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil || code != http.StatusOK {
		t.Fatalf("crown: %d %s", code, raw)
	}
	crowned := 0
	for _, m := range listed.Subscriptions {
		if m.Orchestrator {
			crowned++
			if m.ID != "claude2" || m.DefaultModel != "sonnet" || m.DefaultEffort != "low" {
				t.Fatalf("crowned: %+v", m)
			}
		}
	}
	if crowned != 1 {
		t.Fatalf("%d subscriptions crowned, want 1: %s", crowned, raw)
	}
	if c := orchestrator(); c.AccountID != "claude2" || c.Model != "sonnet" || c.Effort != "low" {
		t.Fatalf("the Orchestrator did not move to its subscription: %+v", c)
	}

	// New defaults on the crowned subscription reach the Orchestrator.
	if code, raw := cs.api(t, http.MethodPatch, "/api/subscriptions/claude2", map[string]any{"default_model": "opus", "default_effort": "medium"}); code != http.StatusOK {
		t.Fatalf("set defaults: %d %s", code, raw)
	}
	if c := orchestrator(); c.AccountID != "claude2" || c.Model != "opus" || c.Effort != "medium" {
		t.Fatalf("new defaults did not reach the Orchestrator: %+v", c)
	}

	// Crowning the other takes the crown from this one.
	if code, raw := cs.api(t, http.MethodPut, "/api/subscriptions/orchestrator", map[string]any{"id": "claude"}); code != http.StatusOK {
		t.Fatalf("crown: %d %s", code, raw)
	}
	if got := cs.h.subscriptions.OrchestratorSubscription(ctx); got != "claude" {
		t.Fatalf("crown = %q", got)
	}
	if c := orchestrator(); c.AccountID != "claude" {
		t.Fatalf("the Orchestrator did not follow the crown: %+v", c)
	}
	if code, _ := cs.api(t, http.MethodPut, "/api/subscriptions/orchestrator", map[string]any{"id": "nope"}); code != http.StatusNotFound {
		t.Fatalf("crowning an unknown subscription: %d", code)
	}
}

// A subscription's own default model and effort are its account's, so every new chat
// and run on it starts with them; a model its CLI does not list is ignored.
func TestSubscriptionDefaultsAreItsAccounts(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	a := claudeAccount("claude", true)
	a.Models = append(a.Models, protocol.AgentModel{ID: "sonnet", DisplayName: "Sonnet", DefaultEffort: "medium",
		Efforts: []protocol.AgentEffort{{ID: "low", Label: "Low"}, {ID: "medium", Label: "Medium"}}})
	cs.connectAgentWorker(t, "w1", "box", a)
	account := func() protocol.AgentAccount {
		t.Helper()
		for _, a := range cs.h.subscriptions.FleetAccounts(ctx) {
			if a.ID == "claude" {
				return a
			}
		}
		t.Fatal("no claude account")
		return protocol.AgentAccount{}
	}
	defaults := func(a protocol.AgentAccount) (string, string) {
		for _, m := range a.Models {
			if m.IsDefault {
				return m.ID, m.DefaultEffort
			}
		}
		return "", ""
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/subscriptions/claude", map[string]any{"default_model": "sonnet", "default_effort": "low"}); code != http.StatusOK {
		t.Fatalf("set defaults: %d %s", code, raw)
	}
	if got := account(); got.DefaultModel != "sonnet" {
		t.Fatalf("default model = %q", got.DefaultModel)
	} else if m, e := defaults(got); m != "sonnet" || e != "low" {
		t.Fatalf("default = %s/%s, want sonnet/low", m, e)
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/subscriptions/claude", map[string]any{"default_model": "gone"}); code != http.StatusOK {
		t.Fatalf("set defaults: %d %s", code, raw)
	}
	if got := account(); got.DefaultModel != "opus" {
		t.Fatalf("a model the CLI does not list became the default: %q", got.DefaultModel)
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/subscriptions/claude", map[string]any{"default_model": ""}); code != http.StatusOK {
		t.Fatalf("clear defaults: %d %s", code, raw)
	}
	if p, _ := cs.st.GetSubscription(ctx, "claude"); p.DefaultModel != "" || p.DefaultEffort != "" {
		t.Fatalf("cleared: %q %q", p.DefaultModel, p.DefaultEffort)
	}
}

// An agent a person set aside is out of the roster: listed as inactive, and nothing is
// placed on it until it is turned on again.
func TestInactiveAgentIsOutOfTheRoster(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	set := func(agent string, active bool, want int) []string {
		t.Helper()
		code, raw := cs.api(t, http.MethodPut, "/api/agents/"+agent+"/active", map[string]any{"active": active})
		var out struct {
			Agents []string `json:"inactive"`
		}
		if err := json.Unmarshal(raw, &out); code != want || (want == http.StatusOK && err != nil) {
			t.Fatalf("set %s active=%v: %d %s", agent, active, code, raw)
		}
		return out.Agents
	}
	if got := set("pi", false, http.StatusOK); len(got) != 1 || got[0] != "pi" {
		t.Fatalf("inactive = %v", got)
	}
	if got := set("opencode", false, http.StatusOK); len(got) != 2 || got[0] != "opencode" || got[1] != "pi" {
		t.Fatalf("inactive = %v", got)
	}
	idx, err := cs.h.loadProviderIndex(ctx)
	if err != nil || !idx.AgentBlocked("pi") || idx.AgentBlocked("claude") {
		t.Fatalf("pi blocked=%v claude blocked=%v err=%v", idx.AgentBlocked("pi"), idx.AgentBlocked("claude"), err)
	}
	code, raw := cs.api(t, http.MethodGet, "/api/agents/roster", nil)
	var roster subscription.Roster
	if err := json.Unmarshal(raw, &roster); err != nil || code != http.StatusOK {
		t.Fatalf("roster: %d %s", code, raw)
	}
	if !slices.Equal(roster.Inactive, []string{"opencode", "pi"}) || len(roster.Order) != 9 || roster.Order[0] != "claude" || roster.ByUse || roster.Arranged {
		t.Fatalf("roster: %+v", roster)
	}
	// Every agent's candidate sign-in kinds ride along, so the sign-in dialog knows them up front.
	if k := roster.LoginFlows; len(k) != 9 || !slices.Equal(k["grok"], []protocol.LoginFlowKind{protocol.LoginFlowDeviceLink, protocol.LoginFlowBrowserLink}) || k["kiro"] == nil || len(k["kiro"]) != 0 {
		t.Fatalf("roster login_flows: %+v", k)
	}
	if got := set("pi", true, http.StatusOK); len(got) != 1 || got[0] != "opencode" {
		t.Fatalf("inactive after turning pi on = %v", got)
	}
	if idx, _ := cs.h.loadProviderIndex(ctx); idx.AgentBlocked("pi") {
		t.Fatal("pi is still blocked")
	}
	set("not-an-agent", false, http.StatusBadRequest)
}

// Until a person arranges them, the subscriptions follow the machines' evidence of which
// agents are used; after a person's own reorder the hub leaves the order alone.
func TestSubscriptionsFollowUseUntilAPersonArrangesThem(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	grok := protocol.AgentAccount{ID: "grok", Agent: "grok", ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	codex := protocol.AgentAccount{ID: "codex", Agent: "codex", ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	cs.connectAgentWorker(t, "w1", "box", grok, claudeAccount("claude", true), codex, claudeAccount("claude2", false))
	order := func() []string {
		t.Helper()
		var out []string
		for _, a := range cs.h.subscriptions.FleetAccounts(ctx) {
			if a.Agent != "mock" {
				out = append(out, a.ID)
			}
		}
		return out
	}
	report := func(use ...protocol.AgentUse) {
		t.Helper()
		b, err := json.Marshal(protocol.MachineFacts{AgentUse: use})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.UpdateWorkerFacts(ctx, "w1", string(b), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		cs.h.subscriptions.OrderByUse(ctx)
	}

	// No evidence: how widely each agent is used; one agent's subscriptions stay in the
	// order they were added.
	report()
	if got := order(); !slices.Equal(got, []string{"claude", "claude2", "codex", "grok"}) {
		t.Fatalf("with no evidence: %v", got)
	}
	// Evidence comes first.
	report(
		protocol.AgentUse{Agent: "grok", Days: []string{"2026-12-01", "2026-12-02", "2026-12-03"}, Sessions: 4},
		protocol.AgentUse{Agent: "codex", Days: []string{"2026-12-01", "2026-12-02"}, Sessions: 90},
	)
	if got := order(); !slices.Equal(got, []string{"grok", "codex", "claude", "claude2"}) {
		t.Fatalf("by use: %v", got)
	}
	if r := cs.h.subscriptions.Roster(ctx); !r.ByUse || r.Arranged || r.Order[0] != "grok" || r.Order[1] != "codex" || r.Order[2] != "claude" {
		t.Fatalf("roster: %+v", r)
	}

	// A person's own order stays, whatever the machines report later.
	var all []string
	for _, a := range cs.h.subscriptions.FleetAccounts(ctx) {
		all = append(all, a.ID)
	}
	slices.Sort(all)
	if code, raw := cs.api(t, http.MethodPut, "/api/subscriptions/order", map[string]any{"ids": all}); code != http.StatusOK {
		t.Fatalf("reorder: %d %s", code, raw)
	}
	mine := order()
	report(protocol.AgentUse{Agent: "codex", Days: []string{"2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04"}, Sessions: 9})
	if got := order(); !slices.Equal(got, mine) {
		t.Fatalf("the hub reordered a person's arrangement: %v, was %v", got, mine)
	}
	if r := cs.h.subscriptions.Roster(ctx); !r.Arranged {
		t.Fatalf("roster: %+v", r)
	}
}
