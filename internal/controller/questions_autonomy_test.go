package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func TestQuestionAutonomySettingsAndValidation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	// Defaults: Level 0 (manual), recommendation-first, safety valve [risk, policy].
	code, raw := cs.api(t, http.MethodGet, "/api/questions/settings", nil)
	if code != 200 {
		t.Fatalf("GET settings: %d %s", code, raw)
	}
	var s QuestionSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.AutonomyLevel != store.QuestionAutonomyManual ||
		s.AnswerSource != QuestionAnswerSourceRecommendation ||
		!slices.Equal(s.SafetyValveCategories, []string{"risk", "policy"}) {
		t.Fatalf("unexpected defaults: %+v", s)
	}

	// Update to Level 2, orchestrator review, custom safety valve.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           "2",
		"answer_source":            "orchestrator",
		"safety_valve_categories":  []string{"Risk", "security"},
		"auto_delegate":            []string{"permission"},
		"delegation_grace_seconds": 45,
	})
	if code != 200 {
		t.Fatalf("PUT settings: %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.AutonomyLevel != store.QuestionAutonomyFullAutopilot ||
		s.AnswerSource != QuestionAnswerSourceOrchestrator ||
		!slices.Equal(s.SafetyValveCategories, []string{"risk", "security"}) ||
		s.DelegationGraceSeconds != 45 {
		t.Fatalf("updated settings mismatch: %+v", s)
	}

	// Explicit empty safety valve clears it.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           "auto_override",
		"answer_source":            "recommendation",
		"safety_valve_categories":  []string{},
		"delegation_grace_seconds": 10,
	})
	if code != 200 {
		t.Fatalf("PUT empty safety valve: %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.SafetyValveCategories) != 0 || s.AutonomyLevel != store.QuestionAutonomyAutoOverride {
		t.Fatalf("expected empty safety valve and auto_override: %+v", s)
	}

	// Reject invalid autonomy_level and answer_source.
	if code, _ := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"autonomy_level": "turbo", "delegation_grace_seconds": 10}); code != 400 {
		t.Fatalf("expected 400 for invalid autonomy_level, got %d", code)
	}
	if code, _ := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"answer_source": "oracle", "delegation_grace_seconds": 10}); code != 400 {
		t.Fatalf("expected 400 for invalid answer_source, got %d", code)
	}
}

func TestQuestionAutonomyLevels012RecommendationFirst(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	ctx := context.Background()

	// Level 0 (manual): halts and waits in Needs You.
	chat0 := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat0, "question")
	q0 := cs.waitQuestion(t, chat0.ID, "level 0 open", func(x store.Question) bool { return x.Status == store.QuestionOpen })
	queue0, err := cs.h.questionQueue(ctx, false, "")
	if err != nil || len(queue0) != 1 || queue0[0].ID != q0.ID {
		t.Fatalf("level 0 should appear in Needs You: %+v err=%v", queue0, err)
	}
	cs.postQuestion(t, q0, "answer", map[string]any{"option_id": "option_1"})
	waitFor(t, 5*time.Second, "chat0 idle", func() bool { return chatIdle(mustSession(t, cs.st, chat0.ID).Status) })

	// Level 1 (auto_override): picks agent recommendation with grace wait, commits after grace, and leaves Needs You.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyAutoOverride,
		"answer_source":            QuestionAnswerSourceRecommendation,
		"delegation_grace_seconds": 1,
	}); code != 200 {
		t.Fatalf("put level 1: %d %s", code, raw)
	}
	chat1 := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat1, "question")
	q1 := cs.waitQuestion(t, chat1.ID, "level 1 decided with grace", func(x store.Question) bool {
		return x.Status == store.QuestionDelegated && x.Delegation != nil && x.Delegation.State == store.DelegationDecided
	})
	if q1.Delegation.Source != QuestionAnswerSourceRecommendation || q1.Delegation.OptionID != "option_1" || q1.Delegation.DeliverAt == nil {
		t.Fatalf("level 1 delegation mismatch: %+v", q1.Delegation)
	}
	// After grace expires, it commits and leaves Needs You.
	cs.waitReply(t, chat1.ID, "Syre auto-answered with your recommendation", `"Yes"`)
	q1 = cs.waitQuestion(t, chat1.ID, "level 1 delivered", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q1.Delegation.State != store.DelegationDelivered {
		t.Fatalf("level 1 expected delivered delegation state, got %+v", q1.Delegation)
	}
	if queue1, _ := cs.h.questionQueue(ctx, false, ""); len(queue1) != 0 {
		t.Fatalf("committed level 1 question should leave Needs You, got %d", len(queue1))
	}

	// Level 2 (full_autopilot): commits immediately with zero grace wait, never enters Needs You, appears in Decisions Log, and can be overridden!
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyFullAutopilot,
		"answer_source":            QuestionAnswerSourceRecommendation,
		"delegation_grace_seconds": 60, // must be ignored in Level 2
	}); code != 200 {
		t.Fatalf("put level 2: %d %s", code, raw)
	}
	chat2 := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	start := time.Now()
	cs.send(t, chat2, "question")
	cs.waitReply(t, chat2.ID, "Syre auto-answered with your recommendation", `"Yes"`)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("level 2 took too long (%v); should have zero grace wait", elapsed)
	}
	q2 := cs.waitQuestion(t, chat2.ID, "level 2 answered", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q2.Delegation == nil || q2.Delegation.AutonomyLevel != store.QuestionAutonomyFullAutopilot || q2.Delegation.Source != QuestionAnswerSourceRecommendation {
		t.Fatalf("level 2 delegation metadata: %+v", q2.Delegation)
	}
	if queue2, _ := cs.h.questionQueue(ctx, false, ""); len(queue2) != 0 {
		t.Fatalf("level 2 question must never be in Needs You, got %d", len(queue2))
	}

	// Decisions audit log endpoint lists both auto-decided questions.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/decisions?days=7", nil)
	if code != 200 {
		t.Fatalf("GET /api/questions/decisions: %d %s", code, raw)
	}
	var decResp struct {
		Questions []QuestionView `json:"questions"`
	}
	if err := json.Unmarshal(raw, &decResp); err != nil {
		t.Fatal(err)
	}
	if len(decResp.Questions) < 2 {
		t.Fatalf("expected at least 2 auto-decided questions in decisions log, got %d", len(decResp.Questions))
	}

	// Override / Send Correction on the Level 2 auto-answered question.
	waitFor(t, 5*time.Second, "chat2 idle", func() bool { return chatIdle(mustSession(t, cs.st, chat2.ID).Status) })
	cs.postQuestion(t, q2, "answer", map[string]any{"option_id": "option_2"})
	cs.waitReply(t, chat2.ID, "[Syre] Correction to your question "+q2.SID, `Syre had auto-answered "Yes"`, `"No, keep the strict exit criteria"`)
	q2After, _ := cs.st.GetQuestion(ctx, q2.ID)
	if q2After.Delegation.State != store.DelegationOverridden || !q2After.Answer.Correction || q2After.Answer.By.Actor != store.ActorUser {
		t.Fatalf("override failed: deleg=%+v ans=%+v", q2After.Delegation, q2After.Answer)
	}
}

func TestQuestionAutonomyPerProjectOverrideAndSafetyValve(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Create two projects: one overriding to Level 2, one overriding to Level 0.
	if err := cs.st.CreateProject(ctx, store.Project{
		ID:       "proj-auto",
		SID:      "p-auto1",
		Name:     "Autopilot Proj",
		Autonomy: store.AutonomyPolicy{QuestionAutonomy: store.QuestionAutonomyFullAutopilot},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{
		ID:       "proj-manual",
		SID:      "p-man01",
		Name:     "Manual Proj",
		Autonomy: store.AutonomyPolicy{QuestionAutonomy: store.QuestionAutonomyManual},
	}); err != nil {
		t.Fatal(err)
	}

	tkAuto, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: "proj-auto", Kind: store.TicketKindFeature, Title: "Auto task", Status: store.TicketStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	tkManual, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: "proj-manual", Kind: store.TicketKindFeature, Title: "Manual task", Status: store.TicketStatusRunning})
	if err != nil {
		t.Fatal(err)
	}

	chatAuto := store.ChatSession{ID: "chat-proj-auto", Title: "Auto chat", Backend: store.ChatBackendAgent, Agent: "codex", TicketID: tkAuto.ID}
	chatManual := store.ChatSession{ID: "chat-proj-manual", Title: "Manual chat", Backend: store.ChatBackendAgent, Agent: "codex", TicketID: tkManual.ID}
	for _, c := range []store.ChatSession{chatAuto, chatManual} {
		if err := cs.st.CreateChatSession(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	// Global is Level 0 (manual): project-level Level 2 overrides it!
	qAuto, _, err := cs.h.createOrReuseQuestion(ctx, chatAuto, store.Question{
		ChatID: chatAuto.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Proceed with cleanup?", Category: "routine", Recommendation: "option_1", Rationale: "Safe cleanup",
		Options: []store.QuestionOption{{ID: "option_1", Label: "Yes", Recommended: true}, {ID: "option_2", Label: "No"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, qAuto); lvl != store.QuestionAutonomyFullAutopilot {
		t.Fatalf("expected project override full_autopilot, got %q", lvl)
	}
	if answered, ok := cs.h.tryImmediateAutopilot(ctx, qAuto, true); !ok || answered.Status != store.QuestionAnswered {
		t.Fatalf("expected immediate autopilot answer, ok=%v status=%s", ok, answered.Status)
	}

	// Safety-valve category ("risk" / "policy") halts EVEN in Level 2!
	qRisk, _, err := cs.h.createOrReuseQuestion(ctx, chatAuto, store.Question{
		ChatID: chatAuto.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Drop production table?", Category: "risk", Recommendation: "option_1", Rationale: "Faster",
		Options: []store.QuestionOption{{ID: "option_1", Label: "Yes", Recommended: true}, {ID: "option_2", Label: "No"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, qRisk); lvl != store.QuestionAutonomyManual {
		t.Fatalf("safety valve must force manual, got %q", lvl)
	}
	if _, ok := cs.h.tryImmediateAutopilot(ctx, qRisk, true); ok {
		t.Fatal("safety valve question must not auto-answer")
	}

	// Global Level 2, but project override is Level 0 (manual): halts!
	if _, err := cs.h.saveQuestionSettings(ctx, QuestionSettings{
		AutonomyLevel:          store.QuestionAutonomyFullAutopilot,
		AnswerSource:           QuestionAnswerSourceRecommendation,
		DelegationGraceSeconds: 30,
	}); err != nil {
		t.Fatal(err)
	}
	qMan, _, err := cs.h.createOrReuseQuestion(ctx, chatManual, store.Question{
		ChatID: chatManual.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Rename symbol?", Category: "routine", Recommendation: "option_1", Rationale: "Clearer",
		Options: []store.QuestionOption{{ID: "option_1", Label: "Yes", Recommended: true}, {ID: "option_2", Label: "No"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, qMan); lvl != store.QuestionAutonomyManual {
		t.Fatalf("project manual override must beat global full_autopilot, got %q", lvl)
	}
}

func TestQuestionAutonomyOrchestratorFallbackLevel2(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	ctx := context.Background()

	// Configure Level 2 with Orchestrator review (so it falls back to orchestrator instead of recommendation).
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           store.QuestionAutonomyFullAutopilot,
		"answer_source":            QuestionAnswerSourceOrchestrator,
		"delegation_grace_seconds": 60, // zero grace wait in Level 2
	}); code != 200 {
		t.Fatalf("put settings: %d %s", code, raw)
	}
	_ = cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct, "fleet_tools": true})
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})

	start := time.Now()
	cs.send(t, chat, "question")
	cs.waitReply(t, chat.ID, "The orchestrator answered on the user's behalf", `"Yes"`, "Mock orchestrator")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("level 2 orchestrator fallback took %v; expected zero grace wait", elapsed)
	}
	q := cs.waitQuestion(t, chat.ID, "delivered", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q.Delegation == nil || q.Delegation.Source != QuestionAnswerSourceOrchestrator || q.Delegation.AutonomyLevel != store.QuestionAutonomyFullAutopilot {
		t.Fatalf("expected orchestrator fallback metadata, got %+v", q.Delegation)
	}
	if queue, _ := cs.h.questionQueue(ctx, false, ""); len(queue) != 0 {
		t.Fatalf("level 2 question should not appear in Needs You, got %d", len(queue))
	}

	// Also verify status=decisions query filter works on /api/questions.
	code, raw := cs.api(t, http.MethodGet, "/api/questions?status=decisions", nil)
	if code != 200 || !strings.Contains(string(raw), q.SID) {
		t.Fatalf("GET /api/questions?status=decisions: %d %s", code, raw)
	}
}
