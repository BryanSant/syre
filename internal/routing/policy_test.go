package routing

import (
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

func testProviderIndex(now time.Time, accounts []protocol.AgentAccount, extraDirectives ...store.Directive) ProviderIndex {
	idx := ProviderIndex{
		Now:      now,
		Agents:   map[string]store.Directive{},
		Accounts: map[string]store.Directive{},
		Reported: append([]protocol.AgentAccount(nil), accounts...),
	}
	for _, d := range extraDirectives {
		if d.Params.Scope == store.DirectiveScopeAccount {
			idx.Accounts[d.Target] = PreferDirective(idx.Accounts[d.Target], d)
		} else {
			idx.Agents[strings.ToLower(d.Target)] = PreferDirective(idx.Agents[strings.ToLower(d.Target)], d)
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

func TestRoutingMatcherRules(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	policy := store.NormalizeRoutingPolicy(&store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {
				{
					Name: "p0-security-bug",
					Match: &store.RoutingMatcher{
						Kinds:    []store.IssueKind{"bug"},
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
	d1 := Evaluate(policy, Input{
		Stage:         store.RoutingStageImplement,
		Issue:         IssueContext{Kind: "bug", Labels: []string{"backend", "security"}, Priority: "P0"},
		ProviderIndex: idx,
	})
	if !d1.Matched || d1.RuleName != "p0-security-bug" || d1.Selected.Agent != "claude" || d1.Selected.Model != "opus" {
		t.Fatalf("d1 = %+v, want p0-security-bug / claude opus", d1)
	}

	// Bug without matching label falls through to epic rule when EpicSID matches.
	d2 := Evaluate(policy, Input{
		Stage:         store.RoutingStageImplement,
		Issue:         IssueContext{Kind: "bug", Labels: []string{"ui"}, Priority: "P0", EpicID: "uuid-9", EpicSID: "iepic9"},
		ProviderIndex: idx,
	})
	if !d2.Matched || d2.RuleName != "epic-specific" || d2.Selected.Agent != "agy" {
		t.Fatalf("d2 = %+v, want epic-specific / agy", d2)
	}

	// Unmatched issue falls through to default rule.
	d3 := Evaluate(policy, Input{
		Stage:         store.RoutingStageImplement,
		Issue:         IssueContext{Kind: "feature", Priority: "P2"},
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
	d1 := Evaluate(policy, Input{
		Stage:         store.RoutingStageImplement,
		ProviderIndex: idx,
		ActiveCounts:  map[string]int{"claude-1": 2, "codex-1": 1, "agy-1": 0},
	})
	if d1.Selected.AccountID != "agy-1" {
		t.Fatalf("d1 selected %q, want agy-1", d1.Selected.AccountID)
	}

	// Deterministic tie-break by pool order (codex-1 and agy-1 both at 1 -> codex-1 wins).
	d2 := Evaluate(policy, Input{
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
	d3 := Evaluate(policy, Input{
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
	d1 := Evaluate(policy, Input{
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
	d2 := Evaluate(waitPolicy, Input{
		Stage:           store.RoutingStageImplement,
		ProviderIndex:   idxEx,
		MachineAccounts: machineAcctsEx,
	})
	if !d2.WaitForReset || d2.ResetsAt == nil || !d2.ResetsAt.Equal(resetAt) {
		t.Fatalf("d2 = %+v, want WaitForReset until %v", d2, resetAt)
	}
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
		dec := Evaluate(policy, Input{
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
			dec := Evaluate(policy, Input{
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
