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
					Kinds:    []store.IssueKind{"bug"},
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
					Match: &store.RoutingMatcher{Kinds: []store.IssueKind{"hotfix"}},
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
