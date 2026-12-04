package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func testAgentAccount(id, agent string, loggedIn bool, exhaustedUntil *time.Time) protocol.AgentAccount {
	state := protocol.AuthOK
	if !loggedIn {
		state = protocol.AuthLoggedOut
	}
	a := protocol.AgentAccount{
		ID:            id,
		Agent:         agent,
		Label:         id,
		IsDefault:     true,
		ChatSupported: true,
		Auth:          protocol.AgentAuthStatus{State: state},
	}
	if exhaustedUntil != nil {
		u := exhaustedUntil.UTC()
		a.Usage = []protocol.AgentRateLimit{
			{Window: "5h", State: "exhausted", ResetsAt: &u},
		}
	}
	return a
}

func testProviderIndex(now time.Time, accounts []protocol.AgentAccount, extraDirectives ...store.Directive) providerIndex {
	idx := providerIndex{
		now:      now,
		agents:   map[string]store.Directive{},
		accounts: map[string]store.Directive{},
		reported: append([]protocol.AgentAccount(nil), accounts...),
	}
	for _, d := range extraDirectives {
		if d.Params.Scope == store.DirectiveScopeAccount {
			idx.accounts[d.Target] = preferDirective(idx.accounts[d.Target], d)
		} else {
			idx.agents[strings.ToLower(d.Target)] = preferDirective(idx.agents[strings.ToLower(d.Target)], d)
		}
	}
	for _, a := range accounts {
		if _, exists := idx.accounts[a.ID]; exists {
			continue
		}
		if u, ex := exhaustedWindow(a, now); ex && u.ResetsAt != nil && u.ResetsAt.After(now) {
			until := u.ResetsAt.UTC()
			idx.accounts[a.ID] = store.Directive{
				Kind:       store.DirectiveProviderDisable,
				Target:     a.ID,
				Until:      &until,
				Provenance: store.ProvenanceSystem,
				Reason:     "usage window exhausted",
				Params:     store.DirectiveParams{Scope: store.DirectiveScopeAccount},
			}
		}
	}
	return idx
}

func TestRoutingPolicyValidation(t *testing.T) {
	t.Parallel()

	valid := &store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			"plan": {{
				Pool: []store.RoutingEntry{{Agent: "claude", Model: "opus", Effort: "high"}},
			}},
			"implement": {{
				Name: "p0-bugs",
				Match: &store.RoutingMatcher{
					Kinds:    []string{"bug"},
					Labels:   []string{"urgent"},
					Priority: []string{"p0"},
					EpicID:   "tk-epic1",
				},
				Pool:         []store.RoutingEntry{{AccountID: "claude-sub-1", Agent: "claude", Model: "opus", Effort: "high"}},
				Strategy:     "priority_order",
				OnExhaustion: "wait_for_reset",
			}},
			"verify":      {{Pool: []store.RoutingEntry{{Agent: "codex"}}}},
			"review":      {{Pool: []store.RoutingEntry{{AccountID: "codex-sub-1", Agent: "codex", Model: "gpt-5", Effort: "medium"}}, Strategy: "best_on_machine"}},
			"orchestrate": {{Pool: []store.RoutingEntry{{Agent: "agy", Model: "gemini-4-neon"}}, Strategy: "load_balance_even", OnExhaustion: "fallback_to_next"}},
		},
	}
	if err := store.ValidateRoutingPolicy(valid); err != nil {
		t.Fatalf("expected valid policy, got error: %v", err)
	}
	norm := store.NormalizeRoutingPolicy(valid)
	if norm.Stages["plan"][0].Strategy != store.RoutingStrategyPriorityOrder {
		t.Fatalf("default strategy = %q, want priority_order", norm.Stages["plan"][0].Strategy)
	}
	if norm.Stages["plan"][0].OnExhaustion != store.RoutingOnExhaustionFallbackToNext {
		t.Fatalf("default on_exhaustion = %q, want fallback_to_next", norm.Stages["plan"][0].OnExhaustion)
	}
	if norm.Stages["implement"][0].Match.Priority[0] != "P0" {
		t.Fatalf("normalized priority = %q, want P0", norm.Stages["implement"][0].Match.Priority[0])
	}

	invalidCases := []struct {
		name   string
		policy *store.RoutingPolicy
	}{
		{
			name: "invalid_stage",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"deploy": {{Pool: []store.RoutingEntry{{Agent: "claude"}}}},
			}},
		},
		{
			name: "invalid_strategy",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{Pool: []store.RoutingEntry{{Agent: "claude"}}, Strategy: "round_robin"}},
			}},
		},
		{
			name: "invalid_on_exhaustion",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{Pool: []store.RoutingEntry{{Agent: "claude"}}, OnExhaustion: "panic"}},
			}},
		},
		{
			name: "empty_pool",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{Pool: nil}},
			}},
		},
		{
			name: "empty_entry",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{Pool: []store.RoutingEntry{{Model: "opus"}}}},
			}},
		},
		{
			name: "invalid_matcher_kind",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{
					Match: &store.RoutingMatcher{Kinds: []string{"hotfix"}},
					Pool:  []store.RoutingEntry{{Agent: "claude"}},
				}},
			}},
		},
		{
			name: "invalid_matcher_priority",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{
					Match: &store.RoutingMatcher{Priority: []string{"P9"}},
					Pool:  []store.RoutingEntry{{Agent: "claude"}},
				}},
			}},
		},
		{
			name: "empty_matcher_label",
			policy: &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
				"implement": {{
					Match: &store.RoutingMatcher{Labels: []string{" "}},
					Pool:  []store.RoutingEntry{{Agent: "claude"}},
				}},
			}},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.ValidateRoutingPolicy(tc.policy); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRoutingMatcherRules(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {
				{
					Name: "p0-security-bug",
					Match: &store.RoutingMatcher{
						Kinds:    []string{"bug"},
						Labels:   []string{"security", "auth"},
						Priority: []string{"P0", "P1"},
					},
					Pool: []store.RoutingEntry{{Agent: "claude", Model: "opus", Effort: "high"}},
				},
				{
					Name:  "epic-specific",
					Match: &store.RoutingMatcher{EpicID: "tk-epic9"},
					Pool:  []store.RoutingEntry{{Agent: "agy", Model: "gemini-4-neon", Effort: "high"}},
				},
				{
					Name: "default",
					Pool: []store.RoutingEntry{{Agent: "codex", Model: "gpt-5", Effort: "medium"}},
				},
			},
		},
	})
	idx := testProviderIndex(now, nil)

	// Matches first rule (bug + security + P0).
	d1 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		Ticket:        RoutingTicketContext{Kind: "bug", Labels: []string{"backend", "security"}, Priority: "P0"},
		ProviderIndex: idx,
	})
	if !d1.Matched || d1.RuleName != "p0-security-bug" || d1.Selected.Agent != "claude" || d1.Selected.Model != "opus" {
		t.Fatalf("d1 = %+v, want p0-security-bug / claude opus", d1)
	}

	// Bug without matching label falls through to epic rule when EpicSID matches.
	d2 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		Ticket:        RoutingTicketContext{Kind: "bug", Labels: []string{"ui"}, Priority: "P0", EpicID: "uuid-9", EpicSID: "tk-epic9"},
		ProviderIndex: idx,
	})
	if !d2.Matched || d2.RuleName != "epic-specific" || d2.Selected.Agent != "agy" {
		t.Fatalf("d2 = %+v, want epic-specific / agy", d2)
	}

	// Unmatched ticket falls through to default rule.
	d3 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		Ticket:        RoutingTicketContext{Kind: "feature", Priority: "P2"},
		ProviderIndex: idx,
	})
	if !d3.Matched || d3.RuleName != "default" || d3.Selected.Agent != "codex" || d3.Selected.Effort != "medium" {
		t.Fatalf("d3 = %+v, want default / codex medium", d3)
	}
}

func TestRoutingStrategyPriorityOrderAndExhaustion(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(45 * time.Minute)
	pastReset := now.Add(-10 * time.Minute)

	pool := []store.RoutingEntry{
		{AccountID: "claude-sub-1", Agent: "claude", Model: "opus", Effort: "high"},
		{AccountID: "codex-sub-1", Agent: "codex", Model: "gpt-5", Effort: "high"},
	}

	t.Run("fallback_to_next_skips_exhausted", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		})
		idx := testProviderIndex(now, []protocol.AgentAccount{
			testAgentAccount("claude-sub-1", "claude", true, &resetAt),
			testAgentAccount("codex-sub-1", "codex", true, nil),
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
		})
		if !dec.Matched || dec.WaitForReset {
			t.Fatalf("unexpected decision: %+v", dec)
		}
		if dec.Selected.AccountID != "codex-sub-1" || dec.Selected.Agent != "codex" || dec.PoolIndex != 1 {
			t.Fatalf("selected = %+v (poolIdx=%d), want codex-sub-1 at pool[1]", dec.Selected, dec.PoolIndex)
		}
	})

	t.Run("wait_for_reset_holds_instead_of_fallback", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionWaitForReset,
				}},
			},
		})
		idx := testProviderIndex(now, []protocol.AgentAccount{
			testAgentAccount("claude-sub-1", "claude", true, &resetAt),
			testAgentAccount("codex-sub-1", "codex", true, nil),
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
		})
		if !dec.Matched || !dec.WaitForReset {
			t.Fatalf("expected WaitForReset=true, got %+v", dec)
		}
		if dec.ResetsAt == nil || !dec.ResetsAt.Equal(resetAt) {
			t.Fatalf("ResetsAt = %v, want %v", dec.ResetsAt, resetAt)
		}
		if dec.Selected.Agent != "" || dec.Selected.AccountID != "" {
			t.Fatalf("expected empty Selected while waiting, got %+v", dec.Selected)
		}
		if dec.BlockedEntry == nil || dec.BlockedEntry.AccountID != "claude-sub-1" {
			t.Fatalf("BlockedEntry = %+v, want claude-sub-1", dec.BlockedEntry)
		}
	})

	t.Run("expired_usage_window_is_eligible_again", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionWaitForReset,
				}},
			},
		})
		idx := testProviderIndex(now, []protocol.AgentAccount{
			testAgentAccount("claude-sub-1", "claude", true, &pastReset),
			testAgentAccount("codex-sub-1", "codex", true, nil),
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
		})
		if !dec.Matched || dec.WaitForReset || dec.Selected.AccountID != "claude-sub-1" {
			t.Fatalf("expected claude-sub-1 after window reset, got %+v", dec)
		}
	})
}

func TestRoutingStrategyLoadBalanceEven(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(30 * time.Minute)
	policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {{
				Pool: []store.RoutingEntry{
					{AccountID: "claude-1", Agent: "claude", Model: "opus"},
					{AccountID: "codex-1", Agent: "codex", Model: "gpt-5"},
					{AccountID: "agy-1", Agent: "agy", Model: "gemini-4-neon"},
				},
				Strategy:     store.RoutingStrategyLoadBalanceEven,
				OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
			}},
		},
	})
	idx := testProviderIndex(now, []protocol.AgentAccount{
		testAgentAccount("claude-1", "claude", true, nil),
		testAgentAccount("codex-1", "codex", true, nil),
		testAgentAccount("agy-1", "agy", true, nil),
	})

	// Picks entry with lowest active count (agy-1 has 0).
	d1 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		ProviderIndex: idx,
		ActiveCounts:  map[string]int{"claude-1": 2, "codex-1": 1, "agy-1": 0},
	})
	if d1.Selected.AccountID != "agy-1" {
		t.Fatalf("d1 selected %q, want agy-1", d1.Selected.AccountID)
	}

	// Deterministic tie-break by pool order (codex-1 and agy-1 both at 1 -> codex-1 wins).
	d2 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		ProviderIndex: idx,
		ActiveCounts:  map[string]int{"claude-1": 3, "codex-1": 1, "agy-1": 1},
	})
	if d2.Selected.AccountID != "codex-1" {
		t.Fatalf("d2 tie-break selected %q, want codex-1", d2.Selected.AccountID)
	}

	// Skips exhausted entry even if its active count is 0.
	idxEx := testProviderIndex(now, []protocol.AgentAccount{
		testAgentAccount("claude-1", "claude", true, nil),
		testAgentAccount("codex-1", "codex", true, nil),
		testAgentAccount("agy-1", "agy", true, &resetAt),
	})
	d3 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		ProviderIndex: idxEx,
		ActiveCounts:  map[string]int{"claude-1": 2, "codex-1": 1, "agy-1": 0},
	})
	if d3.Selected.AccountID != "codex-1" {
		t.Fatalf("d3 with exhausted agy-1 selected %q, want codex-1", d3.Selected.AccountID)
	}
}

func TestRoutingStrategyBestOnMachine(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(20 * time.Minute)
	policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {{
				Pool: []store.RoutingEntry{
					{AccountID: "claude-1", Agent: "claude", Model: "opus", Effort: "high"},
					{AccountID: "codex-1", Agent: "codex", Model: "gpt-5", Effort: "medium"},
					{AccountID: "agy-1", Agent: "agy", Model: "gemini-4-neon"},
				},
				Strategy:     store.RoutingStrategyBestOnMachine,
				OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
			}},
		},
	})

	// Machine has claude-1 logged OUT, codex-1 logged IN, agy-1 logged IN -> picks codex-1.
	machineAccts := []protocol.AgentAccount{
		testAgentAccount("claude-1", "claude", false, nil),
		testAgentAccount("codex-1", "codex", true, nil),
		testAgentAccount("agy-1", "agy", true, nil),
	}
	idx := testProviderIndex(now, machineAccts)
	d1 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:           store.RoutingStageImplement,
		ProviderIndex:   idx,
		MachineAccounts: machineAccts,
	})
	if !d1.Matched || d1.Selected.AccountID != "codex-1" || d1.Selected.Model != "gpt-5" {
		t.Fatalf("d1 = %+v, want codex-1 / gpt-5", d1)
	}

	// With wait_for_reset: if best logged-in account on machine (codex-1) is exhausted, wait!
	waitPolicy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {{
				Pool:         policy.Stages[store.RoutingStageImplement][0].Pool,
				Strategy:     store.RoutingStrategyBestOnMachine,
				OnExhaustion: store.RoutingOnExhaustionWaitForReset,
			}},
		},
	})
	machineAcctsEx := []protocol.AgentAccount{
		testAgentAccount("claude-1", "claude", false, nil),
		testAgentAccount("codex-1", "codex", true, &resetAt),
		testAgentAccount("agy-1", "agy", true, nil),
	}
	idxEx := testProviderIndex(now, machineAcctsEx)
	d2 := evaluateRoutingPolicy(waitPolicy, RoutingInput{
		Stage:           store.RoutingStageImplement,
		ProviderIndex:   idxEx,
		MachineAccounts: machineAcctsEx,
	})
	if !d2.WaitForReset || d2.ResetsAt == nil || !d2.ResetsAt.Equal(resetAt) {
		t.Fatalf("d2 = %+v, want WaitForReset until %v", d2, resetAt)
	}
}

func TestRoutingPerStagePairingImplementVsReview(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Fleet policy: implement with claude opus @ high; review with codex gpt-5 @ medium.
	fleetPolicy := &store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {{
				Name: "impl-default",
				Pool: []store.RoutingEntry{
					{AccountID: "claude-sub-1", Agent: "claude", Model: "opus", Effort: "high"},
				},
			}},
			store.RoutingStageReview: {{
				Name: "review-default",
				Pool: []store.RoutingEntry{
					{AccountID: "codex-sub-1", Agent: "codex", Model: "gpt-5", Effort: "medium"},
				},
			}},
		},
	}
	raw, err := json.Marshal(fleetPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
		t.Fatal(err)
	}

	proj, repo := createProjectAndRepo(t, cs.st, "PairedStages", true, false)
	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Implement feature with paired reviewer",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	acctClaude := testAgentAccount("claude-sub-1", "claude", true, nil)
	acctCodex := testAgentAccount("codex-sub-1", "codex", true, nil)
	fw := cs.connectAgentWorker(t, "w-pair", "box-pair", acctClaude, acctCodex)
	if wRow, err := cs.st.GetWorker(ctx, "w-pair"); err == nil {
		wRow.Agents = []string{"claude", "codex"}
		if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
			t.Fatal(err)
		}
	}

	cs.h.SchedulePending(ctx)
	_ = fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)

	// Verify implement stage dispatched on claude / claude-sub-1 / opus / high.
	sessions, err := cs.st.ListChatSessions(ctx, 20)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("expected chat session, err=%v len=%d", err, len(sessions))
	}
	author := sessions[0]
	if author.Agent != "claude" || author.AccountID != "claude-sub-1" || author.Model != "opus" || author.Effort != "high" {
		t.Fatalf("implement session = (agent=%q acct=%q model=%q effort=%q), want claude/claude-sub-1/opus/high",
			author.Agent, author.AccountID, author.Model, author.Effort)
	}

	// Verify review stage selects codex / codex-sub-1 / gpt-5 / medium.
	revAgent, revAcct, revModel, revEffort, waitReason := cs.h.pickReviewerForTicket(ctx, tk, author)
	if waitReason != "" {
		t.Fatalf("unexpected waitReason: %s", waitReason)
	}
	if revAgent != "codex" || revAcct != "codex-sub-1" || revModel != "gpt-5" || revEffort != "medium" {
		t.Fatalf("review pick = (agent=%q acct=%q model=%q effort=%q), want codex/codex-sub-1/gpt-5/medium",
			revAgent, revAcct, revModel, revEffort)
	}

	// Project-level override for review stage wins over fleet review while keeping fleet implement.
	proj.RoutingPolicy = &store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageReview: {{
				Name: "proj-review-override",
				Pool: []store.RoutingEntry{
					{AccountID: "claude-sub-1", Agent: "claude", Model: "sonnet", Effort: "low"},
				},
			}},
		},
	}
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	revAgent2, revAcct2, revModel2, revEffort2, _ := cs.h.pickReviewerForTicket(ctx, tk, author)
	if revAgent2 != "claude" || revAcct2 != "claude-sub-1" || revModel2 != "sonnet" || revEffort2 != "low" {
		t.Fatalf("project override review pick = (%q,%q,%q,%q), want claude/claude-sub-1/sonnet/low",
			revAgent2, revAcct2, revModel2, revEffort2)
	}
}

func TestRoutingSchedulerWaitForResetHoldsTicket(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	now := time.Now().UTC()
	resetAt := now.Add(2 * time.Hour)

	fleetPolicy := &store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {{
				Name: "prefer-claude-wait",
				Pool: []store.RoutingEntry{
					{AccountID: "claude-sub-1", Agent: "claude", Model: "opus", Effort: "high"},
					{AccountID: "codex-sub-1", Agent: "codex", Model: "gpt-5", Effort: "high"},
				},
				Strategy:     store.RoutingStrategyPriorityOrder,
				OnExhaustion: store.RoutingOnExhaustionWaitForReset,
			}},
		},
	}
	raw, _ := json.Marshal(fleetPolicy)
	if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
		t.Fatal(err)
	}

	proj, repo := createProjectAndRepo(t, cs.st, "WaitResetProj", true, false)
	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Hold until Claude resets",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// claude-sub-1 is exhausted until resetAt; codex-sub-1 is healthy.
	acctClaude := testAgentAccount("claude-sub-1", "claude", true, &resetAt)
	acctCodex := testAgentAccount("codex-sub-1", "codex", true, nil)
	_ = cs.connectAgentWorker(t, "w-wait", "box-wait", acctClaude, acctCodex)
	if wRow, err := cs.st.GetWorker(ctx, "w-wait"); err == nil {
		wRow.Agents = []string{"claude", "codex"}
		if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
			t.Fatal(err)
		}
	}

	cs.h.SchedulePending(ctx)

	// Ticket must remain ready (NOT dispatched to codex-sub-1).
	got, err := cs.st.GetTicket(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TicketStatusReady {
		t.Fatalf("ticket status = %q, want ready (held by wait_for_reset)", got.Status)
	}

	// ExplainPlacement (DryRun) must report WaitForReset and clear reason.
	res, err := cs.srv.service.DispatchTask(ctx, DispatchRequest{
		ProjectID: proj.ID,
		TicketID:  tk.ID,
		RepoPath:  "/tmp/repo",
		Prompt:    tk.Title,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("ExplainPlacement failed: %v", err)
	}
	if res.WorkerID != "" {
		t.Fatalf("expected empty WorkerID when held by wait_for_reset, got %q", res.WorkerID)
	}
	if res.Placement == nil || res.Placement.Routing == nil || !res.Placement.Routing.WaitForReset {
		t.Fatalf("expected Placement.Routing.WaitForReset=true, got %+v", res.Placement)
	}
	if res.Placement.Routing.ResetsAt == nil {
		t.Fatalf("expected Placement.Routing.ResetsAt to be populated")
	}

	// providerWaitPhrases should also surface the wait reason.
	phrases := cs.h.providerWaitPhrases(ctx, time.UTC)
	foundPhrase := false
	for _, p := range phrases {
		if strings.Contains(p, "claude-sub-1") && strings.Contains(p, "exhausted") {
			foundPhrase = true
		}
	}
	if !foundPhrase {
		t.Fatalf("expected providerWaitPhrases to include claude-sub-1 exhausted, got %v", phrases)
	}
}

func TestRoutingPolicyREST(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.MarshalWrite(&buf, body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		cs.srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. PUT /api/settings with invalid routing_policy -> 400.
	rec := doReq(http.MethodPut, "/api/settings", map[string]any{
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"unknown_stage": []map[string]any{
					{"pool": []map[string]any{{"agent": "claude"}}},
				},
			},
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/settings invalid stage = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// 2. PUT /api/settings with valid routing_policy -> 200 and GET returns it.
	rec = doReq(http.MethodPut, "/api/settings", map[string]any{
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"implement": []map[string]any{{
					"name":          "fleet-impl",
					"strategy":      "load_balance_even",
					"on_exhaustion": "wait_for_reset",
					"pool": []map[string]any{
						{"account_id": "claude-1", "agent": "claude", "model": "opus", "effort": "high"},
					},
				}},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings valid = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodGet, "/api/settings", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d, want 200", rec.Code)
	}
	var gotSettings settingsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &gotSettings); err != nil {
		t.Fatal(err)
	}
	if gotSettings.RoutingPolicy == nil || len(gotSettings.RoutingPolicy.Stages["implement"]) != 1 {
		t.Fatalf("GET /api/settings routing_policy = %+v, want 1 implement rule", gotSettings.RoutingPolicy)
	}

	// 3. POST /api/projects with invalid routing_policy -> 400.
	rec = doReq(http.MethodPost, "/api/projects", map[string]any{
		"name": "BadRoutingProj",
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"review": []map[string]any{
					{"strategy": "bad_strat", "pool": []map[string]any{{"agent": "codex"}}},
				},
			},
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/projects invalid routing = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// 4. POST /api/projects with valid routing_policy -> 201.
	rec = doReq(http.MethodPost, "/api/projects", map[string]any{
		"name": "GoodRoutingProj",
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"review": []map[string]any{{
					"pool": []map[string]any{{"agent": "codex", "model": "gpt-5", "effort": "medium"}},
				}},
			},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/projects valid = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var proj store.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &proj); err != nil {
		t.Fatal(err)
	}

	// 5. GET /api/autopilot/routing?project_id=... returns merged effective policy (fleet implement + project review).
	rec = doReq(http.MethodGet, "/api/autopilot/routing?project_id="+proj.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/autopilot/routing = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var rr autopilotRoutingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Effective == nil || len(rr.Effective.Stages["implement"]) != 1 || len(rr.Effective.Stages["review"]) != 1 {
		t.Fatalf("effective merged policy = %+v, want both implement and review stages", rr.Effective)
	}

	// 6. PUT /api/autopilot/routing with invalid empty pool -> 400.
	rec = doReq(http.MethodPut, "/api/autopilot/routing", map[string]any{
		"stages": map[string]any{
			"verify": []map[string]any{{"pool": []map[string]any{}}},
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/autopilot/routing empty pool = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// 7. PATCH /api/projects/{id} updating routing_policy -> 200.
	rec = doReq(http.MethodPatch, "/api/projects/"+proj.ID, map[string]any{
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"review": []map[string]any{{
					"strategy": "best_on_machine",
					"pool":     []map[string]any{{"agent": "agy", "model": "gemini-4-neon"}},
				}},
			},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/projects/{id} = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var updatedProj store.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &updatedProj); err != nil {
		t.Fatal(err)
	}
	if updatedProj.RoutingPolicy == nil || updatedProj.RoutingPolicy.Stages["review"][0].Strategy != store.RoutingStrategyBestOnMachine {
		t.Fatalf("updated project routing_policy = %+v, want best_on_machine", updatedProj.RoutingPolicy)
	}
}
