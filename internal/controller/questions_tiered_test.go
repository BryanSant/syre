package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestTieredDecisionSettingsValidation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	// Defaults: tiered category routes + auto_answer_hard_to_reverse=false.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/questions/settings: %d %s", code, raw)
	}
	var s QuestionSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.AutoAnswerHardToReverse {
		t.Fatalf("expected auto_answer_hard_to_reverse default false, got true")
	}
	wantDefaults := map[string]string{
		"implementation": DecisionRouteLocalRecommendation,
		"tooling":        DecisionRouteLocalRecommendation,
		"testing":        DecisionRouteLocalRecommendation,
		"routine":        DecisionRouteLocalRecommendation,
		"architecture":   DecisionRouteOrchestrator,
		"product":        DecisionRouteHumanOnly,
		"risk":           DecisionRouteHumanOnly,
		"policy":         DecisionRouteHumanOnly,
	}
	for k, want := range wantDefaults {
		if got := s.CategoryRoutes[k]; got != want {
			t.Fatalf("default category_routes[%q] = %q, want %q (all=%v)", k, got, want, s.CategoryRoutes)
		}
	}

	// Update category_routes (normalized) and auto_answer_hard_to_reverse=true.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"category_routes": map[string]string{
			" Implementation ": "LOCAL_RECOMMENDATION",
			"Architecture":     "Orchestrator",
			"UX":               "human_only",
		},
		"auto_answer_hard_to_reverse": true,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT tiered settings: %d %s", code, raw)
	}
	s = QuestionSettings{}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if !s.AutoAnswerHardToReverse {
		t.Fatalf("expected auto_answer_hard_to_reverse=true after PUT")
	}
	if len(s.CategoryRoutes) != 3 ||
		s.CategoryRoutes["implementation"] != DecisionRouteLocalRecommendation ||
		s.CategoryRoutes["architecture"] != DecisionRouteOrchestrator ||
		s.CategoryRoutes["ux"] != DecisionRouteHumanOnly {
		t.Fatalf("unexpected normalized category_routes: %v", s.CategoryRoutes)
	}

	// Partial PUT omitting category_routes and auto_answer_hard_to_reverse preserves both.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyAutoOverride,
	})
	if code != http.StatusOK {
		t.Fatalf("partial PUT: %d %s", code, raw)
	}
	s = QuestionSettings{}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if !s.AutoAnswerHardToReverse || s.CategoryRoutes["ux"] != DecisionRouteHumanOnly {
		t.Fatalf("partial PUT should preserve tiered fields: %+v", s)
	}

	// Explicit empty map clears category_routes and flips auto_answer_hard_to_reverse back to false.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"category_routes":             map[string]string{},
		"auto_answer_hard_to_reverse": false,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT empty category_routes: %d %s", code, raw)
	}
	s = QuestionSettings{}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.AutoAnswerHardToReverse || len(s.CategoryRoutes) != 0 {
		t.Fatalf("expected empty category_routes and false flag, got %+v", s)
	}

	// Reject invalid route target.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"category_routes": map[string]string{"architecture": "oracle"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid category_routes target, got %d %s", code, raw)
	}

	// Reject empty/whitespace category key.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"category_routes": map[string]string{"   ": DecisionRouteOrchestrator},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty category_routes key, got %d %s", code, raw)
	}
}

func TestTieredDecisionRouterCategoriesAndFallback(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	asking := store.ChatSession{
		ID:      "chat-tiered-asking",
		Title:   "Asking session",
		Backend: store.ChatBackendAgent,
		Agent:   "claude",
	}
	if err := cs.st.CreateChatSession(ctx, asking); err != nil {
		t.Fatal(err)
	}

	// Configure auto_override with 60s grace and default tiered routes.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyAutoOverride,
		"delegation_grace_seconds": 60,
	}); code != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", code, raw)
	}

	makeQ := func(prompt, cat string, withRec bool) store.Question {
		t.Helper()
		q := store.Question{
			ChatID:    asking.ID,
			Kind:      store.QuestionKindQuestion,
			Source:    store.QuestionSourceAskUser,
			Prompt:    prompt,
			Category:  cat,
			AllowText: true,
			Options: []store.QuestionOption{
				{ID: "option_1", Label: "Option A", Recommended: withRec},
				{ID: "option_2", Label: "Option B"},
			},
		}
		if withRec {
			q.Recommendation = "option_1"
			q.Rationale = "Cleaner and faster."
		}
		created, _, err := cs.h.createOrReuseQuestion(ctx, asking, q)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}

	// 1. local_recommendation with NO recommendation and NO orchestrator running -> stays open for human.
	qNoOrch := makeQ("Pick a lint rule?", "tooling", false)
	cs.h.afterQuestionCreated(qNoOrch)
	got, _ := cs.st.GetQuestion(ctx, qNoOrch.ID)
	if got.Status != store.QuestionOpen || got.Delegation != nil {
		t.Fatalf("expected open without orchestrator, got status=%s deleg=%+v", got.Status, got.Delegation)
	}

	// Now create an active orchestrator chat (status working so sendNextDelegation queues without needing a worker).
	orch := store.ChatSession{
		ID:         "chat-tiered-orch",
		Title:      "Orchestrator",
		Backend:    store.ChatBackendAgent,
		Agent:      "claude",
		FleetTools: true,
		Status:     protocol.ChatStatusWorking,
	}
	if err := cs.st.CreateChatSession(ctx, orch); err != nil {
		t.Fatal(err)
	}

	// 2. implementation (local_recommendation) WITH recommendation -> local recommendation + 60s grace countdown.
	qImpl := makeQ("Use table-driven subtests?", "implementation", true)
	cs.h.afterQuestionCreated(qImpl)
	got, _ = cs.st.GetQuestion(ctx, qImpl.ID)
	if got.Status != store.QuestionDelegated || got.Delegation == nil ||
		got.Delegation.State != store.DelegationDecided ||
		got.Delegation.Source != QuestionAnswerSourceRecommendation ||
		got.Delegation.DeliverAt == nil {
		t.Fatalf("implementation should use local_recommendation with grace, got status=%s deleg=%+v", got.Status, got.Delegation)
	}

	// 3. tooling (local_recommendation) WITHOUT recommendation -> falls back to orchestrator.
	qToolNoRec := makeQ("Which linter config preset?", "tooling", false)
	cs.h.afterQuestionCreated(qToolNoRec)
	got, _ = cs.st.GetQuestion(ctx, qToolNoRec.ID)
	if got.Status != store.QuestionDelegated || got.Delegation == nil ||
		got.Delegation.State != store.DelegationPending ||
		got.Delegation.Source != QuestionAnswerSourceOrchestrator ||
		got.Delegation.ChatID != orch.ID ||
		got.Delegation.DeliverAt != nil {
		t.Fatalf("tooling without rec should fall back to orchestrator pending, got status=%s deleg=%+v", got.Status, got.Delegation)
	}

	// 4. architecture (orchestrator) WITH recommendation -> still routes to orchestrator, NOT local_recommendation!
	qArch := makeQ("Split service into two packages?", "architecture", true)
	cs.h.afterQuestionCreated(qArch)
	got, _ = cs.st.GetQuestion(ctx, qArch.ID)
	if got.Status != store.QuestionDelegated || got.Delegation == nil ||
		got.Delegation.State != store.DelegationPending ||
		got.Delegation.Source != QuestionAnswerSourceOrchestrator ||
		got.Delegation.ChatID != orch.ID ||
		got.Delegation.DeliverAt != nil {
		t.Fatalf("architecture must route to orchestrator even with recommendation, got status=%s deleg=%+v", got.Status, got.Delegation)
	}

	// 5. product (human_only) WITH recommendation -> halts for human with NO countdown.
	qProd := makeQ("Change default billing tier?", "product", true)
	cs.h.afterQuestionCreated(qProd)
	got, _ = cs.st.GetQuestion(ctx, qProd.ID)
	if got.Status != store.QuestionOpen || got.Delegation != nil {
		t.Fatalf("product (human_only) must halt for human with no countdown, got status=%s deleg=%+v", got.Status, got.Delegation)
	}

	// 6. Switch to full_autopilot: implementation commits immediately, architecture skips immediate
	// local answer (routes to orchestrator), and product/risk/policy still halt for human!
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyFullAutopilot,
	}); code != http.StatusOK {
		t.Fatalf("PUT full_autopilot: %d %s", code, raw)
	}

	qImplFull := makeQ("Inline helper function?", "implementation", true)
	if ans, ok := cs.h.tryImmediateAutopilot(ctx, qImplFull, true); !ok || ans.Status != store.QuestionAnswered {
		t.Fatalf("full_autopilot implementation should commit immediately, ok=%v status=%s", ok, ans.Status)
	}

	qArchFull := makeQ("Adopt event bus?", "architecture", true)
	if _, ok := cs.h.tryImmediateAutopilot(ctx, qArchFull, true); ok {
		t.Fatal("full_autopilot architecture must NOT use local_recommendation")
	}

	for _, cat := range []string{"product", "risk", "policy"} {
		qHalt := makeQ("Halt check for "+cat+"?", cat, true)
		if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, qHalt); lvl != store.QuestionAutonomyManual {
			t.Fatalf("category %q must force manual in full_autopilot, got %q", cat, lvl)
		}
		if _, ok := cs.h.tryImmediateAutopilot(ctx, qHalt, true); ok {
			t.Fatalf("category %q must not auto-answer in full_autopilot", cat)
		}
		cs.h.afterQuestionCreated(qHalt)
		got, _ = cs.st.GetQuestion(ctx, qHalt.ID)
		if got.Status != store.QuestionOpen || got.Delegation != nil {
			t.Fatalf("category %q must stay open with no countdown, got status=%s deleg=%+v", cat, got.Status, got.Delegation)
		}
	}
}

func TestTieredDecisionHardToReverseGating(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Validate ask_user reversibility validation.
	baseAsk := askUserInput{
		Question: "Drop legacy column?",
		Context:  "Schema cleanup for SYR-EVMCR",
		WhyNow:   "Blocks migration",
		Options: []askOption{
			{Label: "Yes", Consequence: "Drops column permanently", Recommended: true},
			{Label: "No", Consequence: "Keeps column"},
		},
		Rationale: "Unused for 30 days",
	}
	okAsk := baseAsk
	okAsk.Reversibility = "HARD_TO_REVERSE"
	if verr := validateAsk(normalizeAskInput(okAsk)); verr != nil {
		t.Fatalf("expected valid hard_to_reverse ask_user, got %v", verr)
	}
	badAsk := baseAsk
	badAsk.Reversibility = "permanent"
	if verr := validateAsk(normalizeAskInput(badAsk)); verr == nil {
		t.Fatal("expected validation error for invalid reversibility")
	}

	chat := store.ChatSession{
		ID:      "chat-rev",
		Title:   "Reversibility chat",
		Backend: store.ChatBackendAgent,
		Agent:   "claude",
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	// Enable full_autopilot + auto_delegate=["implementation"], leaving auto_answer_hard_to_reverse=false (default).
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyFullAutopilot,
		"auto_delegate":  []string{"implementation"},
	}); code != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", code, raw)
	}

	qHard, _, err := cs.h.createOrReuseQuestion(ctx, chat, store.Question{
		ChatID:         chat.ID,
		Kind:           store.QuestionKindQuestion,
		Source:         store.QuestionSourceAskUser,
		Prompt:         "Delete old S3 bucket?",
		Category:       "implementation",
		Reversibility:  store.QuestionReversibilityHardToReverse,
		Recommendation: "option_1",
		Rationale:      "Saves cost",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Delete", Recommended: true},
			{ID: "option_2", Label: "Keep"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verify SQLite round-trip of Reversibility.
	loaded, err := cs.st.GetQuestion(ctx, qHard.ID)
	if err != nil || loaded.Reversibility != store.QuestionReversibilityHardToReverse {
		t.Fatalf("SQLite round-trip reversibility = %q, err=%v", loaded.Reversibility, err)
	}

	// With AutoAnswerHardToReverse=false, hard_to_reverse ALWAYS halts for human with NO countdown.
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, loaded); lvl != store.QuestionAutonomyManual {
		t.Fatalf("hard_to_reverse must force manual by default, got %q", lvl)
	}
	if cs.h.autoDelegates(ctx, loaded) {
		t.Fatal("hard_to_reverse must block autoDelegates by default")
	}
	if _, ok := cs.h.tryImmediateAutopilot(ctx, loaded, true); ok {
		t.Fatal("hard_to_reverse must block tryImmediateAutopilot by default")
	}
	cs.h.afterQuestionCreated(loaded)
	after, _ := cs.st.GetQuestion(ctx, loaded.ID)
	if after.Status != store.QuestionOpen || after.Delegation != nil {
		t.Fatalf("hard_to_reverse must stay open with no countdown, got status=%s deleg=%+v", after.Status, after.Delegation)
	}

	// Opt into auto_answer_hard_to_reverse=true -> implementation hard_to_reverse can now auto-answer.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"auto_answer_hard_to_reverse": true,
	}); code != http.StatusOK {
		t.Fatalf("PUT auto_answer_hard_to_reverse=true: %d %s", code, raw)
	}
	if ans, ok := cs.h.tryImmediateAutopilot(ctx, loaded, true); !ok || ans.Status != store.QuestionAnswered {
		t.Fatalf("expected hard_to_reverse implementation to auto-answer when opted in, ok=%v status=%s", ok, ans.Status)
	}

	// Safety-valve category ("risk") STILL halts even when auto_answer_hard_to_reverse=true!
	qHardRisk, _, err := cs.h.createOrReuseQuestion(ctx, chat, store.Question{
		ChatID:         chat.ID,
		Kind:           store.QuestionKindQuestion,
		Source:         store.QuestionSourceAskUser,
		Prompt:         "Rotate root keys?",
		Category:       "risk",
		Reversibility:  store.QuestionReversibilityHardToReverse,
		Recommendation: "option_1",
		Rationale:      "Scheduled rotation",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Rotate", Recommended: true},
			{ID: "option_2", Label: "Wait"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cs.h.tryImmediateAutopilot(ctx, qHardRisk, true); ok {
		t.Fatal("risk category must still halt even when auto_answer_hard_to_reverse=true")
	}
}

func TestTieredDecisionOrchestratorPostDecisionGraceCountdown(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	orch := store.ChatSession{
		ID:         "chat-grace-orch",
		Title:      "Orchestrator",
		Backend:    store.ChatBackendAgent,
		Agent:      "claude",
		FleetTools: true,
		Status:     protocol.ChatStatusWorking,
	}
	asking := store.ChatSession{
		ID:      "chat-grace-asking",
		Title:   "Asking",
		Backend: store.ChatBackendAgent,
		Agent:   "claude",
	}
	for _, c := range []store.ChatSession{orch, asking} {
		if err := cs.st.CreateChatSession(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyAutoOverride,
		"delegation_grace_seconds": 120,
	}); code != http.StatusOK {
		t.Fatalf("PUT settings: %d %s", code, raw)
	}

	q, _, err := cs.h.createOrReuseQuestion(ctx, asking, store.Question{
		ChatID:         asking.ID,
		Kind:           store.QuestionKindQuestion,
		Source:         store.QuestionSourceAskUser,
		Prompt:         "Use gRPC or REST between hub and worker?",
		Category:       "architecture",
		Recommendation: "option_1",
		Rationale:      "Lower latency",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "gRPC", Recommended: true},
			{ID: "option_2", Label: "REST"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: afterQuestionCreated routes architecture -> orchestrator (pending, NO countdown yet).
	cs.h.afterQuestionCreated(q)
	pending, _ := cs.st.GetQuestion(ctx, q.ID)
	if pending.Status != store.QuestionDelegated || pending.Delegation == nil ||
		pending.Delegation.State != store.DelegationPending || pending.Delegation.DeliverAt != nil {
		t.Fatalf("expected pending delegation with no DeliverAt before orchestrator decides, got status=%s deleg=%+v", pending.Status, pending.Delegation)
	}

	// Step 2: Orchestrator calls answer_question -> grace countdown starts AFTER the decision.
	beforeDecide := time.Now()
	res, err := cs.h.decideDelegated(ctx, orch.ID, answerQuestionInput{
		Question:  q.SID,
		Option:    "REST",
		Rationale: "REST matches existing hub endpoints and avoids extra protobuf codegen.",
	})
	if err != nil {
		t.Fatalf("decideDelegated: %v", err)
	}
	if !strings.Contains(res, "REST") {
		t.Fatalf("unexpected decideDelegated response: %s", res)
	}

	decided, _ := cs.st.GetQuestion(ctx, q.ID)
	if decided.Status != store.QuestionDelegated || decided.Delegation == nil ||
		decided.Delegation.State != store.DelegationDecided ||
		decided.Delegation.Label != "REST" ||
		decided.Delegation.Rationale == "" ||
		decided.Delegation.DeliverAt == nil {
		t.Fatalf("expected post-decision grace state, got status=%s deleg=%+v", decided.Status, decided.Delegation)
	}
	rem := decided.Delegation.DeliverAt.Sub(beforeDecide)
	if rem < 110*time.Second || rem > 130*time.Second {
		t.Fatalf("expected ~120s grace DeliverAt after orchestrator decision, got %v", rem)
	}

	// Step 3: User can Hold the post-decision countdown while reviewing the Orchestrator's rationale.
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/hold", nil)
	if code != http.StatusOK {
		t.Fatalf("POST hold: %d %s", code, raw)
	}
	held, _ := cs.st.GetQuestion(ctx, q.ID)
	if held.Delegation == nil || held.Delegation.HeldAt == nil || held.Delegation.HeldRemainingMS <= 0 {
		t.Fatalf("expected held delegation countdown, got %+v", held.Delegation)
	}

	// Step 4: User can override before commit.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/answer", map[string]any{"option_id": "option_1"})
	if code != http.StatusOK {
		t.Fatalf("POST override answer: %d %s", code, raw)
	}
	overridden, _ := cs.st.GetQuestion(ctx, q.ID)
	if overridden.Status != store.QuestionAnswered || overridden.Delegation.State != store.DelegationOverridden || overridden.Answer.OptionID != "option_1" {
		t.Fatalf("expected overridden answer option_1, got status=%s deleg=%+v ans=%+v", overridden.Status, overridden.Delegation, overridden.Answer)
	}
}

func TestEscalateToHumanMCPToolEndToEnd(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	w := cs.connectAgentWorker(t, "w-esc", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	orchChat, open, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": true})
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, w.mcpURL(open.MCPServers[0]), tok)
	if err != nil {
		t.Fatalf("connect orchestrator MCP: %v", err)
	}
	defer sess.Close()

	// Mark orchestrator working (preserving MCPTokenHash) so delegateQuestionWithLevel doesn't dispatch a mock turn.
	orchCur, err := cs.st.GetChatSession(ctx, orchChat.ID)
	if err != nil {
		t.Fatal(err)
	}
	orchCur.Status = protocol.ChatStatusWorking
	if err := cs.st.UpdateChatSession(ctx, orchCur); err != nil {
		t.Fatal(err)
	}

	asking := store.ChatSession{
		ID:      "chat-esc-asking",
		Title:   "Asking agent",
		Backend: store.ChatBackendAgent,
		Agent:   "claude",
	}
	if err := cs.st.CreateChatSession(ctx, asking); err != nil {
		t.Fatal(err)
	}

	q, _, err := cs.h.createOrReuseQuestion(ctx, asking, store.Question{
		ChatID:   asking.ID,
		Kind:     store.QuestionKindQuestion,
		Source:   store.QuestionSourceAskUser,
		Prompt:   "Should we deprecate the v1 webhook payload?",
		Category: "architecture",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Yes, deprecate now"},
			{ID: "option_2", Label: "Keep both"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.h.delegateQuestionWithLevel(ctx, q.ID, true, store.QuestionAutonomyFullAutopilot); err != nil {
		t.Fatalf("delegateQuestionWithLevel: %v", err)
	}
	// While silently delegated in full_autopilot, it is hidden from the Decisions queue.
	if queue, _ := cs.h.questionQueue(ctx, false, ""); len(queue) != 0 {
		t.Fatalf("expected silent full_autopilot delegation hidden from queue, got %d", len(queue))
	}

	// Validation: empty reason fails.
	resErr, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "escalate_to_human",
		Arguments: map[string]any{"question_id": q.SID, "reason": "   "},
	})
	if err == nil && (resErr == nil || !resErr.IsError) {
		t.Fatalf("expected error for empty reason, got res=%+v err=%v", resErr, err)
	}

	// Validation: unknown question_id fails.
	resErr, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "escalate_to_human",
		Arguments: map[string]any{"question_id": "q-doesnotexist", "reason": "Unsure"},
	})
	if err == nil && (resErr == nil || !resErr.IsError) {
		t.Fatalf("expected error for unknown question_id, got res=%+v err=%v", resErr, err)
	}

	// Valid escalation via MCP tool.
	reason := "Requires product owner sign-off on breaking webhook change."
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "escalate_to_human",
		Arguments: map[string]any{"question_id": q.SID, "reason": reason},
	})
	if err != nil || res.IsError {
		t.Fatalf("escalate_to_human failed: res=%+v err=%v", res, err)
	}
	var outText string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			outText += tc.Text
		}
	}
	if !strings.Contains(outText, q.SID) || !strings.Contains(outText, reason) {
		t.Fatalf("unexpected escalate_to_human output: %q", outText)
	}

	// Question is now open, DelegationEscalated, with EscalationReason set and no countdown.
	after, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.QuestionOpen || after.Delegation == nil ||
		after.Delegation.State != store.DelegationEscalated ||
		after.Delegation.EscalationReason != reason ||
		after.Delegation.DeliverAt != nil {
		t.Fatalf("unexpected escalated question state: status=%s deleg=%+v", after.Status, after.Delegation)
	}

	// Question now appears in the Decisions queue for the human.
	queue, err := cs.h.questionQueue(ctx, false, "")
	if err != nil || len(queue) != 1 || queue[0].ID != q.ID {
		t.Fatalf("escalated question should appear in Decisions queue: %+v err=%v", queue, err)
	}

	// Browser received the fleet.update broadcast for the escalated question.
	waitFor(t, 3*time.Second, "browser escalated broadcast", func() bool {
		// Verify via GET /api/questions/{sid} as well.
		code, raw := cs.api(t, http.MethodGet, "/api/questions/"+q.SID, nil)
		return code == http.StatusOK && strings.Contains(string(raw), `"escalated"`) && strings.Contains(string(raw), reason)
	})

	// Fleet event recorded with action="escalated".
	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{ChatID: asking.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	foundEvent := false
	for _, ev := range events {
		if ev.Kind == store.EventKindQuestion && ev.Action == "escalated" && strings.Contains(ev.Summary, reason) {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatalf("expected fleet event action=escalated, got %+v", events)
	}

	// orchestratorIdle afterwards must NOT overwrite DelegationEscalated with DelegationFailed.
	cs.h.orchestratorIdle(ctx, orchChat)
	afterIdle, _ := cs.st.GetQuestion(ctx, q.ID)
	if afterIdle.Delegation.State != store.DelegationEscalated {
		t.Fatalf("orchestratorIdle must preserve DelegationEscalated, got %s", afterIdle.Delegation.State)
	}

	// Re-escalating an already-open question returns an error.
	resErr, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "escalate_to_human",
		Arguments: map[string]any{"question_id": q.SID, "reason": "Still unsure"},
	})
	if err == nil && (resErr == nil || !resErr.IsError) {
		t.Fatalf("expected error re-escalating open question, got res=%+v err=%v", resErr, err)
	}
}

func TestAcceptDelegationEndpoint(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Configure a long grace period (600s) so the timer won't fire on its own during the test.
	if _, err := cs.h.saveQuestionSettings(ctx, QuestionSettings{
		AutonomyLevel:                store.QuestionAutonomyAutoOverride,
		AnswerSource:                 QuestionAnswerSourceOrchestrator,
		DelegationGraceSeconds:       600,
		AutoPermissionTimeoutSeconds: DefaultAutoPermissionTimeoutSeconds,
	}); err != nil {
		t.Fatal(err)
	}

	orch := store.ChatSession{
		ID:         "chat-orch-accept",
		Title:      "Orchestrator",
		Backend:    store.ChatBackendAgent,
		Agent:      "claude",
		FleetTools: true,
		Status:     protocol.ChatStatusWorking,
	}
	if err := cs.st.CreateChatSession(ctx, orch); err != nil {
		t.Fatal(err)
	}
	asking := store.ChatSession{
		ID:      "chat-ask-accept",
		Title:   "Asking agent",
		Backend: store.ChatBackendAgent,
		Agent:   "claude",
	}
	if err := cs.st.CreateChatSession(ctx, asking); err != nil {
		t.Fatal(err)
	}

	// Start an active ask_user waiter in a goroutine to verify immediate delivery on /accept.
	type askRes struct {
		text string
		err  error
	}
	askCh := make(chan askRes, 1)
	go func() {
		txt, err := cs.h.askUser(ctx, asking.ID, askUserInput{
			Question: "Which storage engine should we use for the cache?",
			Context:  "We need fast local lookups for session metadata.",
			WhyNow:   "Blocking the storage PR.",
			Category: "architecture",
			Options: []askOption{
				{Label: "SQLite", Consequence: "Zero external dependencies"},
				{Label: "Postgres", Consequence: "Shared across hosts"},
			},
		})
		askCh <- askRes{text: txt, err: err}
	}()

	var q store.Question
	waitFor(t, 3*time.Second, "question created and delegated pending", func() bool {
		qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: asking.ID, Limit: 5})
		if len(qs) == 1 && qs[0].Status == store.QuestionDelegated && qs[0].Delegation != nil && qs[0].Delegation.State == store.DelegationPending {
			q = qs[0]
			return true
		}
		return false
	})

	// Accepting while DelegationPending (no proposal yet) returns 400.
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/accept", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 accepting pending delegation, got %d %s", code, raw)
	}

	// Orchestrator proposes option_2 ("Postgres") with rationale -> enters DelegationDecided with 600s grace.
	if _, err := cs.h.decideDelegated(ctx, orch.ID, answerQuestionInput{
		Question:  q.SID,
		Option:    "Postgres",
		Rationale: "Shared across hosts matches the multi-worker fleet architecture.",
	}); err != nil {
		t.Fatalf("decideDelegated: %v", err)
	}

	// User clicks Accept now via POST /api/questions/{sid}/accept -> commits immediately.
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/accept", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("POST /accept: %d %s", code, raw)
	}
	var accepted QuestionView
	if err := json.Unmarshal(raw, &accepted); err != nil {
		t.Fatal(err)
	}
	if accepted.Status != store.QuestionAnswered {
		t.Fatalf("expected status=answered, got %s", accepted.Status)
	}
	if accepted.Answer == nil || accepted.Answer.OptionID != "option_2" || accepted.Answer.Label != "Postgres" {
		t.Fatalf("unexpected answer: %+v", accepted.Answer)
	}
	if accepted.Answer.By.Actor != store.ActorUser {
		t.Fatalf("expected answer.by.actor=user, got %q", accepted.Answer.By.Actor)
	}
	if accepted.Delegation == nil || accepted.Delegation.State != store.DelegationDelivered {
		t.Fatalf("expected delegation.state=delivered (not overridden), got %+v", accepted.Delegation)
	}
	if accepted.Delegation.DeliverAt != nil || accepted.Delegation.HeldAt != nil {
		t.Fatalf("expected deliver_at and held_at cleared, got %+v", accepted.Delegation)
	}

	// The ask_user waiter must unblock immediately with the accepted answer.
	select {
	case res := <-askCh:
		if res.err != nil {
			t.Fatalf("askUser returned error: %v", res.err)
		}
		if !strings.Contains(res.text, "Postgres") {
			t.Fatalf("expected delivered ask_user text to contain Postgres, got %q", res.text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ask_user to receive accepted answer immediately")
	}

	// Fleet event recorded with action="accepted" and actor="user".
	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{ChatID: asking.ID, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	foundAccepted := false
	for _, ev := range events {
		if ev.Kind == store.EventKindQuestion && ev.Action == "accepted" && ev.Cause.Actor == store.ActorUser {
			foundAccepted = true
			break
		}
	}
	if !foundAccepted {
		t.Fatalf("expected fleet event action=accepted actor=user, got %+v", events)
	}

	// Accepting an already-answered question returns 409 Conflict.
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/accept", map[string]any{}); code != http.StatusConflict {
		t.Fatalf("expected 409 accepting answered question, got %d %s", code, raw)
	}

	// Accepting a held proposal also commits immediately and clears held state.
	q2, _, err := cs.h.createOrReuseQuestion(ctx, asking, store.Question{
		ChatID:   asking.ID,
		Kind:     store.QuestionKindQuestion,
		Source:   store.QuestionSourceAskUser,
		Prompt:   "Enable strict mode?",
		Category: "implementation",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Yes", Recommended: true},
			{ID: "option_2", Label: "No"},
		},
		Recommendation: "option_1",
		Rationale:      "Catches subtle bugs early.",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Accepting an open (non-delegated) question returns 400.
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q2.SID+"/accept", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 accepting open question, got %d %s", code, raw)
	}
	if _, ok := cs.h.autoAnswerByRecommendation(ctx, q2, store.QuestionAutonomyAutoOverride, 10*time.Minute, false); !ok {
		t.Fatal("expected autoAnswerByRecommendation to succeed")
	}
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q2.SID+"/hold", map[string]any{}); code != http.StatusOK {
		t.Fatalf("POST /hold q2: %d %s", code, raw)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q2.SID+"/accept", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("POST /accept held q2: %d %s", code, raw)
	}
	var accepted2 QuestionView
	if err := json.Unmarshal(raw, &accepted2); err != nil {
		t.Fatal(err)
	}
	if accepted2.Status != store.QuestionAnswered || accepted2.Answer == nil || accepted2.Answer.OptionID != "option_1" ||
		accepted2.Answer.By.Actor != store.ActorUser || accepted2.Delegation.State != store.DelegationDelivered ||
		accepted2.Delegation.HeldAt != nil || accepted2.Delegation.HeldRemainingMS != 0 {
		t.Fatalf("unexpected accepted held question state: %+v", accepted2)
	}
}
