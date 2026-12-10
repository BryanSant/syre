package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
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
			Agents []string `json:"agents"`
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
	code, raw := cs.api(t, http.MethodGet, "/api/agents/inactive", nil)
	if code != http.StatusOK || string(raw) == "" {
		t.Fatalf("list: %d %s", code, raw)
	}
	if got := set("pi", true, http.StatusOK); len(got) != 1 || got[0] != "opencode" {
		t.Fatalf("inactive after turning pi on = %v", got)
	}
	if idx, _ := cs.h.loadProviderIndex(ctx); idx.AgentBlocked("pi") {
		t.Fatal("pi is still blocked")
	}
	set("not-an-agent", false, http.StatusBadRequest)
}
