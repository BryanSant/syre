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

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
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

func testProviderIndex(now time.Time, accounts []protocol.AgentAccount, extraDirectives ...store.Directive) routing.ProviderIndex {
	idx := routing.ProviderIndex{
		Now:      now,
		Agents:   map[string]store.Directive{},
		Accounts: map[string]store.Directive{},
		Reported: append([]protocol.AgentAccount(nil), accounts...),
	}
	for _, d := range extraDirectives {
		if d.Params.Scope == store.DirectiveScopeAccount {
			idx.Accounts[d.Target] = routing.PreferDirective(idx.Accounts[d.Target], d)
		} else {
			idx.Agents[strings.ToLower(d.Target)] = routing.PreferDirective(idx.Agents[strings.ToLower(d.Target)], d)
		}
	}
	for _, a := range accounts {
		if _, exists := idx.Accounts[a.ID]; exists {
			continue
		}
		if u, ex := a.ExhaustedWindow(now); ex && u.ResetsAt != nil && u.ResetsAt.After(now) {
			until := u.ResetsAt.UTC()
			idx.Accounts[a.ID] = store.Directive{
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
					EpicID:   "iepic1",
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
					Match: &store.RoutingMatcher{EpicID: "iepic9"},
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
		Issue:         RoutingIssueContext{Kind: "bug", Labels: []string{"backend", "security"}, Priority: "P0"},
		ProviderIndex: idx,
	})
	if !d1.Matched || d1.RuleName != "p0-security-bug" || d1.Selected.Agent != "claude" || d1.Selected.Model != "opus" {
		t.Fatalf("d1 = %+v, want p0-security-bug / claude opus", d1)
	}

	// Bug without matching label falls through to epic rule when EpicSID matches.
	d2 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		Issue:         RoutingIssueContext{Kind: "bug", Labels: []string{"ui"}, Priority: "P0", EpicID: "uuid-9", EpicSID: "iepic9"},
		ProviderIndex: idx,
	})
	if !d2.Matched || d2.RuleName != "epic-specific" || d2.Selected.Agent != "agy" {
		t.Fatalf("d2 = %+v, want epic-specific / agy", d2)
	}

	// Unmatched issue falls through to default rule.
	d3 := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         store.RoutingStageImplement,
		Issue:         RoutingIssueContext{Kind: "feature", Priority: "P2"},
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
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Implement feature with paired reviewer",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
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
	revAgent, revAcct, revModel, revEffort, waitReason := cs.h.pickReviewerForIssue(ctx, tk, author)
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
	revAgent2, revAcct2, revModel2, revEffort2, _ := cs.h.pickReviewerForIssue(ctx, tk, author)
	if revAgent2 != "claude" || revAcct2 != "claude-sub-1" || revModel2 != "sonnet" || revEffort2 != "low" {
		t.Fatalf("project override review pick = (%q,%q,%q,%q), want claude/claude-sub-1/sonnet/low",
			revAgent2, revAcct2, revModel2, revEffort2)
	}
}

func TestRoutingSchedulerWaitForResetHoldsIssue(t *testing.T) {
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
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Hold until Claude resets",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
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

	// Issue must remain ready (NOT dispatched to codex-sub-1).
	got, err := cs.st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.IssueStatusReady {
		t.Fatalf("issue status = %q, want ready (held by wait_for_reset)", got.Status)
	}

	// ExplainPlacement (DryRun) must report WaitForReset and clear reason.
	res, err := cs.srv.service.DispatchTask(ctx, fleetapi.DispatchRequest{
		ProjectID: proj.ID,
		IssueID:   tk.ID,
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

	// 5. GET /api/autopilot/policy?project_id=... returns merged effective policy (fleet implement + project review).
	rec = doReq(http.MethodGet, "/api/autopilot/policy?project_id="+proj.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/autopilot/policy = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var bundle AutopilotPolicyBundle
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}
	if bundle.RoutingPolicy == nil || len(bundle.RoutingPolicy.Stages["implement"]) != 1 || len(bundle.RoutingPolicy.Stages["review"]) != 1 {
		t.Fatalf("effective merged policy = %+v, want both implement and review stages", bundle.RoutingPolicy)
	}

	// 6. PUT /api/autopilot/policy with an invalid empty pool -> 400.
	rec = doReq(http.MethodPut, "/api/autopilot/policy", map[string]any{
		"routing_policy": map[string]any{
			"stages": map[string]any{
				"verify": []map[string]any{{"pool": []map[string]any{}}},
			},
		},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /api/autopilot/policy empty pool = %d (%s), want 400", rec.Code, rec.Body.String())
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

func TestRoutingStageOrchestrate(t *testing.T) {
	t.Parallel()

	t.Run("configured_rule_selects_orchestrator_account_model_effort", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		// Worker has claude-1 (default) and agy-1; orchestrate policy prefers agy-1 / gemini-4-neon / high.
		acctClaude := testAgentAccount("claude-1", "claude", true, nil)
		acctClaude.DefaultModel = "sonnet"
		acctAgy := testAgentAccount("agy-1", "agy", true, nil)
		acctAgy.IsDefault = false
		acctAgy.DefaultModel = "gemini-3-pro"
		_ = cs.connectAgentWorker(t, "w-orch", "box-orch", acctClaude, acctAgy)
		if wRow, err := cs.st.GetWorker(ctx, "w-orch"); err == nil {
			wRow.Agents = []string{"claude", "agy"}
			if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
				t.Fatal(err)
			}
		}

		fleetPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageOrchestrate: {{
					Name: "orch-agy",
					Pool: []store.RoutingEntry{
						{AccountID: "agy-1", Agent: "agy", Model: "gemini-4-neon", Effort: "high"},
					},
				}},
			},
		}
		raw, err := json.Marshal(fleetPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.SetSettings(ctx, map[string]string{
			routingPolicySetting:      string(raw),
			orchestratorWorkerSetting: "w-orch",
		}); err != nil {
			t.Fatal(err)
		}

		// POST /api/chats/orchestrator must honor routing_policy.orchestrate.
		code, body := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
		if code != http.StatusOK {
			t.Fatalf("POST /api/chats/orchestrator = %d (%s)", code, body)
		}
		var orch store.ChatSession
		if err := json.Unmarshal(body, &orch); err != nil {
			t.Fatal(err)
		}
		if orch.WorkerID != "w-orch" || orch.Agent != "agy" || orch.AccountID != "agy-1" || orch.Model != "gemini-4-neon" || orch.Effort != "high" {
			t.Fatalf("orchestrator chat = (worker=%q agent=%q acct=%q model=%q effort=%q), want w-orch/agy/agy-1/gemini-4-neon/high",
				orch.WorkerID, orch.Agent, orch.AccountID, orch.Model, orch.Effort)
		}

		// Explicit caller pin on POST /api/chats with fleet_tools=true must NOT be overridden.
		code, body = cs.api(t, http.MethodPost, "/api/chats", map[string]any{
			"title":       "Pinned Orchestrator",
			"fleet_tools": true,
			"agent":       "claude",
			"model":       "opus",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/chats pinned = %d (%s)", code, body)
		}
		var pinned store.ChatSession
		if err := json.Unmarshal(body, &pinned); err != nil {
			t.Fatal(err)
		}
		if pinned.Agent != "claude" || pinned.Model != "opus" {
			t.Fatalf("pinned orchestrator = (agent=%q model=%q), want claude/opus", pinned.Agent, pinned.Model)
		}
	})

	t.Run("fallback_when_no_orchestrate_rule", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		acctClaude := testAgentAccount("claude-1", "claude", true, nil)
		acctClaude.DefaultModel = "sonnet"
		_ = cs.connectAgentWorker(t, "w-orch-fb", "box-orch-fb", acctClaude)
		if err := cs.st.SetSettings(ctx, map[string]string{orchestratorWorkerSetting: "w-orch-fb"}); err != nil {
			t.Fatal(err)
		}

		code, body := cs.api(t, http.MethodPost, "/api/chats/orchestrator", nil)
		if code != http.StatusOK {
			t.Fatalf("POST /api/chats/orchestrator = %d (%s)", code, body)
		}
		var orch store.ChatSession
		if err := json.Unmarshal(body, &orch); err != nil {
			t.Fatal(err)
		}
		if orch.WorkerID != "w-orch-fb" || orch.Agent != "claude" || orch.AccountID != "claude-1" || orch.Model != "sonnet" {
			t.Fatalf("fallback orchestrator = (worker=%q agent=%q acct=%q model=%q), want w-orch-fb/claude/claude-1/sonnet",
				orch.WorkerID, orch.Agent, orch.AccountID, orch.Model)
		}
	})
}

func TestRoutingStagePlan(t *testing.T) {
	t.Parallel()

	t.Run("plan_mode_chat_honors_fleet_and_project_policy_and_explicit_override", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		acctClaude := testAgentAccount("claude-1", "claude", true, nil)
		acctClaude.DefaultModel = "sonnet"
		acctCodex := testAgentAccount("codex-1", "codex", true, nil)
		acctCodex.DefaultModel = "gpt-5"
		acctAgy := testAgentAccount("agy-1", "agy", true, nil)
		acctAgy.DefaultModel = "gemini-3-pro"
		_ = cs.connectAgentWorker(t, "w-plan", "box-plan", acctClaude, acctCodex, acctAgy)
		if wRow, err := cs.st.GetWorker(ctx, "w-plan"); err == nil {
			wRow.Agents = []string{"claude", "codex", "agy"}
			if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
				t.Fatal(err)
			}
		}

		// Fleet plan policy: claude / opus / high.
		fleetPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStagePlan: {{
					Name: "fleet-plan",
					Pool: []store.RoutingEntry{
						{AccountID: "claude-1", Agent: "claude", Model: "opus", Effort: "high"},
					},
				}},
			},
		}
		raw, _ := json.Marshal(fleetPolicy)
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
			t.Fatal(err)
		}

		// 1. Plan-mode chat without explicit agent/model uses fleet plan rule.
		code, body := cs.api(t, http.MethodPost, "/api/chats", map[string]any{
			"title":         "Design Architecture",
			"approval_mode": protocol.ApprovalModePlan,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/chats plan = %d (%s)", code, body)
		}
		var planChat store.ChatSession
		if err := json.Unmarshal(body, &planChat); err != nil {
			t.Fatal(err)
		}
		if planChat.Agent != "claude" || planChat.AccountID != "claude-1" || planChat.Model != "opus" || planChat.Effort != "high" {
			t.Fatalf("fleet plan chat = (agent=%q acct=%q model=%q effort=%q), want claude/claude-1/opus/high",
				planChat.Agent, planChat.AccountID, planChat.Model, planChat.Effort)
		}

		// 2. Project-level plan override wins for chats scoped to that project.
		proj, _ := createProjectAndRepo(t, cs.st, "PlanOverrideProj", true, false)
		proj.RoutingPolicy = &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStagePlan: {{
					Name: "proj-plan",
					Pool: []store.RoutingEntry{
						{AccountID: "agy-1", Agent: "agy", Model: "gemini-4-neon", Effort: "medium"},
					},
				}},
			},
		}
		if err := cs.st.UpdateProject(ctx, proj); err != nil {
			t.Fatal(err)
		}
		code, body = cs.api(t, http.MethodPost, "/api/chats", map[string]any{
			"title":         "Project Plan",
			"project_id":    proj.ID,
			"approval_mode": protocol.ApprovalModePlan,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/chats project plan = %d (%s)", code, body)
		}
		var projPlanChat store.ChatSession
		if err := json.Unmarshal(body, &projPlanChat); err != nil {
			t.Fatal(err)
		}
		if projPlanChat.Agent != "agy" || projPlanChat.AccountID != "agy-1" || projPlanChat.Model != "gemini-4-neon" || projPlanChat.Effort != "medium" {
			t.Fatalf("project plan chat = (agent=%q acct=%q model=%q effort=%q), want agy/agy-1/gemini-4-neon/medium",
				projPlanChat.Agent, projPlanChat.AccountID, projPlanChat.Model, projPlanChat.Effort)
		}

		// 3. Explicit agent/model override on plan-mode chat is preserved.
		code, body = cs.api(t, http.MethodPost, "/api/chats", map[string]any{
			"title":         "Explicit Plan",
			"project_id":    proj.ID,
			"approval_mode": protocol.ApprovalModePlan,
			"agent":         "codex",
			"model":         "gpt-5-mini",
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/chats explicit plan = %d (%s)", code, body)
		}
		var explicitChat store.ChatSession
		if err := json.Unmarshal(body, &explicitChat); err != nil {
			t.Fatal(err)
		}
		if explicitChat.Agent != "codex" || explicitChat.Model != "gpt-5-mini" {
			t.Fatalf("explicit plan chat = (agent=%q model=%q), want codex/gpt-5-mini", explicitChat.Agent, explicitChat.Model)
		}
	})

	t.Run("plan_labeled_issue_dispatches_via_plan_stage_and_dryrun", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		fleetPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStagePlan: {{
					Name: "plan-stage",
					Pool: []store.RoutingEntry{
						{AccountID: "agy-1", Agent: "agy", Model: "gemini-4-neon", Effort: "high"},
					},
				}},
				store.RoutingStageImplement: {{
					Name: "impl-stage",
					Pool: []store.RoutingEntry{
						{AccountID: "codex-1", Agent: "codex", Model: "gpt-5", Effort: "medium"},
					},
				}},
			},
		}
		raw, _ := json.Marshal(fleetPolicy)
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
			t.Fatal(err)
		}

		proj, repo := createProjectAndRepo(t, cs.st, "PlanIssueProj", true, false)
		tk, err := cs.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID,
			Kind:      store.IssueKindFeature,
			Title:     "Write design plan for feature X",
			Labels:    []string{"plan", "architecture"},
			Priority:  "P1",
			Status:    store.IssueStatusReady,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}

		acctAgy := testAgentAccount("agy-1", "agy", true, nil)
		acctCodex := testAgentAccount("codex-1", "codex", true, nil)
		fw := cs.connectAgentWorker(t, "w-ptk", "box-ptk", acctAgy, acctCodex)
		if wRow, err := cs.st.GetWorker(ctx, "w-ptk"); err == nil {
			wRow.Agents = []string{"agy", "codex"}
			if err := cs.st.UpsertWorker(ctx, wRow); err != nil {
				t.Fatal(err)
			}
		}

		// DryRun DispatchTask in ApprovalModePlan resolves plan stage.
		dry, err := cs.srv.service.DispatchTask(ctx, fleetapi.DispatchRequest{
			ProjectID:    proj.ID,
			RepoPath:     "/tmp/repo",
			Prompt:       "Draft plan",
			ApprovalMode: protocol.ApprovalModePlan,
			DryRun:       true,
		})
		if err != nil {
			t.Fatalf("DryRun plan dispatch failed: %v", err)
		}
		if dry.Placement == nil || dry.Placement.Routing == nil || dry.Placement.Routing.Stage != store.RoutingStagePlan {
			t.Fatalf("DryRun placement routing = %+v, want stage=plan", dry.Placement)
		}
		if dry.Agent != "agy" || dry.Model != "gemini-4-neon" {
			t.Fatalf("DryRun plan agent/model = %q/%q, want agy/gemini-4-neon", dry.Agent, dry.Model)
		}

		// Scheduler dispatches plan-labeled issue using plan stage and ApprovalModePlan.
		cs.h.SchedulePending(ctx)
		openMsg := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
		var openPayload protocol.AgentChatOpen
		if err := json.Unmarshal(openMsg.Payload, &openPayload); err != nil {
			t.Fatal(err)
		}
		if openPayload.Agent != "agy" || openPayload.AccountID != "agy-1" || openPayload.Model != "gemini-4-neon" || openPayload.Effort != "high" {
			t.Fatalf("plan issue open = (agent=%q acct=%q model=%q effort=%q), want agy/agy-1/gemini-4-neon/high",
				openPayload.Agent, openPayload.AccountID, openPayload.Model, openPayload.Effort)
		}
		if openPayload.ApprovalMode != protocol.ApprovalModePlan {
			t.Fatalf("plan issue approval_mode = %q, want %q", openPayload.ApprovalMode, protocol.ApprovalModePlan)
		}
	})

	t.Run("plan_fallback_when_no_plan_rule", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)

		acctClaude := testAgentAccount("claude-1", "claude", true, nil)
		acctClaude.DefaultModel = "sonnet"
		_ = cs.connectAgentWorker(t, "w-plan-fb", "box-plan-fb", acctClaude)

		code, body := cs.api(t, http.MethodPost, "/api/chats", map[string]any{
			"title":         "Fallback Plan",
			"approval_mode": protocol.ApprovalModePlan,
		})
		if code != http.StatusCreated {
			t.Fatalf("POST /api/chats fallback plan = %d (%s)", code, body)
		}
		var planChat store.ChatSession
		if err := json.Unmarshal(body, &planChat); err != nil {
			t.Fatal(err)
		}
		if planChat.Agent != "claude" || planChat.AccountID != "claude-1" || planChat.Model != "sonnet" {
			t.Fatalf("fallback plan chat = (agent=%q acct=%q model=%q), want claude/claude-1/sonnet",
				planChat.Agent, planChat.AccountID, planChat.Model)
		}
	})
}

func TestRoutingStageVerify(t *testing.T) {
	t.Parallel()

	t.Run("verify_with_os_constraint_selects_eligible_entry_on_target_host", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		// Linux worker has claude-1; Windows worker has codex-win.
		acctClaude := testAgentAccount("claude-1", "claude", true, nil)
		acctCodexWin := testAgentAccount("codex-win", "codex", true, nil)
		_ = cs.connectAgentWorker(t, "w-linux", "box-linux", acctClaude)
		_ = cs.connectAgentWorker(t, "w-win", "box-win", acctCodexWin)
		if wLinux, err := cs.st.GetWorker(ctx, "w-linux"); err == nil {
			wLinux.OS = "linux"
			wLinux.Agents = []string{"claude"}
			if err := cs.st.UpsertWorker(ctx, wLinux); err != nil {
				t.Fatal(err)
			}
		}
		if wWin, err := cs.st.GetWorker(ctx, "w-win"); err == nil {
			wWin.OS = "windows"
			wWin.Agents = []string{"codex"}
			if err := cs.st.UpsertWorker(ctx, wWin); err != nil {
				t.Fatal(err)
			}
		}

		// Verify policy prefers claude-1, falls back to codex-win.
		fleetPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageVerify: {{
					Name: "verify-pool",
					Pool: []store.RoutingEntry{
						{AccountID: "claude-1", Agent: "claude", Model: "sonnet", Effort: "low"},
						{AccountID: "codex-win", Agent: "codex", Model: "gpt-5", Effort: "medium"},
					},
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		}
		raw, _ := json.Marshal(fleetPolicy)
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
			t.Fatal(err)
		}

		// 1. Verifying with OS=windows skips claude-1 (not on Windows) and picks codex-win on w-win.
		resWin := cs.h.ResolveVerifyRouting(ctx, "", nil, fleetapi.WorkerSelector{OS: "windows"})
		if !resWin.Decision.Matched || resWin.WorkerID != "w-win" || resWin.Decision.Selected.AccountID != "codex-win" || resWin.Decision.Selected.Model != "gpt-5" {
			t.Fatalf("verify windows = %+v, want worker=w-win selected=codex-win/gpt-5", resWin)
		}

		// 2. Verifying with OS=linux picks claude-1 on w-linux.
		resLin := cs.h.ResolveVerifyRouting(ctx, "", nil, fleetapi.WorkerSelector{OS: "linux"})
		if !resLin.Decision.Matched || resLin.WorkerID != "w-linux" || resLin.Decision.Selected.AccountID != "claude-1" || resLin.Decision.Selected.Model != "sonnet" {
			t.Fatalf("verify linux = %+v, want worker=w-linux selected=claude-1/sonnet", resLin)
		}

		// 3. Verifying with unsatisfied OS=darwin returns matched decision with no worker/entry.
		resMac := cs.h.ResolveVerifyRouting(ctx, "", nil, fleetapi.WorkerSelector{OS: "darwin"})
		if !resMac.Decision.Matched || resMac.WorkerID != "" || resMac.Decision.Selected.Agent != "" {
			t.Fatalf("verify darwin = %+v, want matched with empty worker/selected", resMac)
		}

		// 4. DispatchTask DryRun with Kind=verify + OS=windows uses verify stage on w-win.
		// Configure a best_on_machine verify rule so DispatchTask picks w-win first then evaluates on w-win.
		bestPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageVerify: {{
					Name: "verify-best-on-machine",
					Pool: []store.RoutingEntry{
						{AccountID: "claude-1", Agent: "claude", Model: "sonnet", Effort: "low"},
						{AccountID: "codex-win", Agent: "codex", Model: "gpt-5", Effort: "medium"},
					},
					Strategy:     store.RoutingStrategyBestOnMachine,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		}
		rawBest, _ := json.Marshal(bestPolicy)
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(rawBest)}); err != nil {
			t.Fatal(err)
		}
		dry, err := cs.srv.service.DispatchTask(ctx, fleetapi.DispatchRequest{
			RepoPath:       "/tmp/repo",
			Prompt:         "Run Windows verification suite",
			Kind:           store.RoutingStageVerify,
			WorkerSelector: fleetapi.WorkerSelector{OS: "windows"},
			DryRun:         true,
		})
		if err != nil {
			t.Fatalf("DryRun verify dispatch failed: %v", err)
		}
		if dry.WorkerID != "w-win" || dry.Agent != "codex" || dry.Model != "gpt-5" {
			t.Fatalf("DryRun verify = (worker=%q agent=%q model=%q), want w-win/codex/gpt-5", dry.WorkerID, dry.Agent, dry.Model)
		}
		if dry.Placement == nil || dry.Placement.Routing == nil || dry.Placement.Routing.Stage != store.RoutingStageVerify {
			t.Fatalf("DryRun verify placement routing = %+v, want stage=verify", dry.Placement)
		}
	})

	t.Run("verify_wait_for_reset_and_unconfigured_fallback", func(t *testing.T) {
		t.Parallel()
		cs := newChatServer(t)
		ctx := context.Background()

		// Unconfigured fallback returns Matched=false.
		unconf := cs.h.ResolveVerifyRouting(ctx, "", nil, fleetapi.WorkerSelector{OS: "windows"})
		if unconf.Decision.Matched || unconf.WorkerID != "" {
			t.Fatalf("unconfigured verify = %+v, want Matched=false", unconf)
		}

		resetAt := time.Now().UTC().Add(45 * time.Minute)
		acctWinEx := testAgentAccount("codex-win", "codex", true, &resetAt)
		_ = cs.connectAgentWorker(t, "w-win-ex", "box-win-ex", acctWinEx)
		if wWin, err := cs.st.GetWorker(ctx, "w-win-ex"); err == nil {
			wWin.OS = "windows"
			wWin.Agents = []string{"codex"}
			if err := cs.st.UpsertWorker(ctx, wWin); err != nil {
				t.Fatal(err)
			}
		}

		waitPolicy := &store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageVerify: {{
					Name: "verify-wait",
					Pool: []store.RoutingEntry{
						{AccountID: "codex-win", Agent: "codex", Model: "gpt-5"},
					},
					Strategy:     store.RoutingStrategyBestOnMachine,
					OnExhaustion: store.RoutingOnExhaustionWaitForReset,
				}},
			},
		}
		raw, _ := json.Marshal(waitPolicy)
		if err := cs.st.SetSettings(ctx, map[string]string{routingPolicySetting: string(raw)}); err != nil {
			t.Fatal(err)
		}

		res := cs.h.ResolveVerifyRouting(ctx, "", nil, fleetapi.WorkerSelector{OS: "windows"})
		if !res.Decision.Matched || !res.Decision.WaitForReset || res.Decision.ResetsAt == nil {
			t.Fatalf("verify wait_for_reset = %+v, want WaitForReset=true with ResetsAt", res)
		}
		if res.WorkerID != "w-win-ex" {
			t.Fatalf("verify wait_for_reset worker = %q, want w-win-ex", res.WorkerID)
		}
	})
}

func TestSwitchExcludeRoutingPool(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(30 * time.Minute)

	pool := []store.RoutingEntry{
		{AccountID: "claude-1", Agent: "claude", Model: "opus", Effort: "high"},
		{AccountID: "claude-1", Agent: "claude", Model: "sonnet", Effort: "medium"},
		{AccountID: "codex-1", Agent: "codex", Model: "gpt-5", Effort: "medium"},
	}
	accts := []protocol.AgentAccount{
		testAgentAccount("claude-1", "claude", true, nil),
		testAgentAccount("codex-1", "codex", true, nil),
	}
	idx := testProviderIndex(now, accts)

	t.Run("priority_order_skips_exact_agent_model_and_picks_next", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
			Excluded:      []store.RoutingEntry{{Agent: "claude", Model: "opus"}},
		})
		if !dec.Matched || dec.Selected.Agent != "claude" || dec.Selected.Model != "sonnet" || dec.PoolIndex != 1 {
			t.Fatalf("dec = %+v, want claude/sonnet at pool[1]", dec)
		}
	})

	t.Run("priority_order_empty_excluded_model_skips_entire_agent", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
			Excluded:      []store.RoutingEntry{{Agent: "claude"}},
		})
		if !dec.Matched || dec.Selected.Agent != "codex" || dec.Selected.Model != "gpt-5" || dec.PoolIndex != 2 {
			t.Fatalf("dec = %+v, want codex/gpt-5 at pool[2]", dec)
		}
	})

	t.Run("priority_order_skips_excluded_even_with_wait_for_reset", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionWaitForReset,
				}},
			},
		})
		idxEx := testProviderIndex(now, []protocol.AgentAccount{
			testAgentAccount("claude-1", "claude", true, &resetAt),
			testAgentAccount("codex-1", "codex", true, nil),
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idxEx,
			Excluded:      []store.RoutingEntry{{Agent: "claude"}},
		})
		if !dec.Matched || dec.WaitForReset || dec.Selected.Agent != "codex" || dec.Selected.Model != "gpt-5" {
			t.Fatalf("dec = %+v, want codex/gpt-5 without WaitForReset", dec)
		}
	})

	t.Run("load_balance_even_skips_excluded_with_lower_active_count", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyLoadBalanceEven,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         store.RoutingStageImplement,
			ProviderIndex: idx,
			ActiveCounts:  map[string]int{"claude-1": 0, "codex-1": 3},
			Excluded:      []store.RoutingEntry{{Agent: "claude"}},
		})
		if !dec.Matched || dec.Selected.Agent != "codex" || dec.Selected.Model != "gpt-5" {
			t.Fatalf("dec = %+v, want codex/gpt-5", dec)
		}
	})

	t.Run("best_on_machine_skips_excluded_and_picks_next_logged_in", func(t *testing.T) {
		policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
			Stages: map[string][]store.RoutingRule{
				store.RoutingStageImplement: {{
					Pool:         pool,
					Strategy:     store.RoutingStrategyBestOnMachine,
					OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
				}},
			},
		})
		dec := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:           store.RoutingStageImplement,
			ProviderIndex:   idx,
			MachineAccounts: accts,
			Excluded:        []store.RoutingEntry{{Agent: "claude", Model: "opus"}},
		})
		if !dec.Matched || dec.Selected.Agent != "claude" || dec.Selected.Model != "sonnet" {
			t.Fatalf("dec = %+v, want claude/sonnet", dec)
		}
	})

	t.Run("all_pool_entries_excluded_reports_cleanly_across_strategies", func(t *testing.T) {
		allExcluded := []store.RoutingEntry{
			{Agent: "claude", Model: "opus"},
			{Agent: "claude", Model: "sonnet"},
			{Agent: "codex", Model: "gpt-5"},
		}
		for _, strat := range []string{
			store.RoutingStrategyPriorityOrder,
			store.RoutingStrategyLoadBalanceEven,
			store.RoutingStrategyBestOnMachine,
		} {
			policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
				Stages: map[string][]store.RoutingRule{
					store.RoutingStageImplement: {{
						Pool:         pool,
						Strategy:     strat,
						OnExhaustion: store.RoutingOnExhaustionFallbackToNext,
					}},
				},
			})
			dec := evaluateRoutingPolicy(policy, RoutingInput{
				Stage:           store.RoutingStageImplement,
				ProviderIndex:   idx,
				MachineAccounts: accts,
				Excluded:        allExcluded,
			})
			if !dec.Matched {
				t.Fatalf("%s: expected Matched=true, got %+v", strat, dec)
			}
			if dec.Selected.Agent != "" || dec.Selected.AccountID != "" || dec.WaitForReset {
				t.Fatalf("%s: expected empty selection and no wait, got %+v", strat, dec)
			}
			if !strings.Contains(dec.Reason, "excluded") {
				t.Fatalf("%s: expected clear exclusion reason, got %q", strat, dec.Reason)
			}
		}
	})
}

// Load-balance counts: a task run in a chat counts once (through its busy chat), and a PTY
// task an orchestrator spawned (ParentChatID set, no chat of its own) counts for its agent.
func TestActiveRoutingCountsSpawnedPTYTask(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	if err := th.st.UpsertWorker(ctx, store.Worker{ID: "w1", Name: "w1", Status: store.WorkerOnline}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, tk := range []store.Task{
		{ID: "t-chat", SID: "tc", WorkerID: "w1", Agent: "claude", Prompt: "p", Status: protocol.TaskStatusRunning},
		{ID: "t-pty", SID: "tp", WorkerID: "w1", Agent: "codex", Prompt: "p", Status: protocol.TaskStatusRunning, ParentChatID: "c-orch"},
	} {
		if err := th.st.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: "c-run", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude",
		TaskID: "t-chat", Status: protocol.ChatStatusWorking, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	counts := th.h.activeRoutingCounts(ctx)
	if counts["claude"] != 1 || counts["codex"] != 1 {
		t.Fatalf("counts = %v, want claude 1 (its chat, not twice) and codex 1 (the spawned PTY task)", counts)
	}
}
