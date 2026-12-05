package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestQuestionAutonomySettingsAndValidation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	// Defaults: Level 0 (manual), recommendation-first, safety valve [risk, policy], 600s (10m) grace.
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
		s.DelegationGraceSeconds != 600 ||
		s.AutoPermissionTimeoutSeconds != 90 ||
		!slices.Equal(s.SafetyValveCategories, []string{"risk", "policy"}) {
		t.Fatalf("unexpected defaults: %+v", s)
	}

	// Partial PUT omitting delegation_grace_seconds preserves the 600s default.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyAutoOverride,
	})
	if code != 200 {
		t.Fatalf("partial PUT settings: %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.DelegationGraceSeconds != 600 || s.AutonomyLevel != store.QuestionAutonomyAutoOverride {
		t.Fatalf("partial PUT should preserve 600s grace: %+v", s)
	}

	// Update to Level 2, orchestrator review, custom safety valve.
	code, raw = cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":           "2",
		"answer_source":            "orchestrator",
		"safety_valve_categories":  []string{"Risk", "security"},
		"auto_delegate":            []string{"routine"},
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

	// Bounds check for delegation_grace_seconds (0..3600).
	for _, okGrace := range []int{0, 600, 3600} {
		if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"delegation_grace_seconds": okGrace}); code != 200 {
			t.Fatalf("expected 200 for delegation_grace_seconds=%d, got %d %s", okGrace, code, raw)
		}
	}
	for _, badGrace := range []int{-1, 3601} {
		if code, _ := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"delegation_grace_seconds": badGrace}); code != 400 {
			t.Fatalf("expected 400 for delegation_grace_seconds=%d, got %d", badGrace, code)
		}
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
	cs.send(t, chat2, "question")
	cs.waitReply(t, chat2.ID, "Syre auto-answered with your recommendation", `"Yes"`)
	q2 := cs.waitQuestion(t, chat2.ID, "level 2 answered", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q2.Delegation == nil || q2.Delegation.AutonomyLevel != store.QuestionAutonomyFullAutopilot || q2.Delegation.Source != QuestionAnswerSourceRecommendation {
		t.Fatalf("level 2 delegation metadata: %+v", q2.Delegation)
	}
	// Zero grace: committed at once, with no delivery time set (not a wall-clock bound).
	if q2.Delegation.DeliverAt != nil {
		t.Fatalf("level 2 decision scheduled for %v; should have zero grace wait", q2.Delegation.DeliverAt)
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

	cs.send(t, chat, "question")
	cs.waitReply(t, chat.ID, "The orchestrator answered on the user's behalf", `"Yes"`, "Mock orchestrator")
	q := cs.waitQuestion(t, chat.ID, "delivered", func(x store.Question) bool {
		return x.Status == store.QuestionAnswered && x.Answer != nil && x.Answer.DeliveredAt != nil
	})
	if q.Delegation == nil || q.Delegation.Source != QuestionAnswerSourceOrchestrator || q.Delegation.AutonomyLevel != store.QuestionAutonomyFullAutopilot {
		t.Fatalf("expected orchestrator fallback metadata, got %+v", q.Delegation)
	}
	// Zero grace: the decision was committed at once, with no delivery time set (a 60 s
	// grace would also outlast waitReply above).
	if q.Delegation.DeliverAt != nil {
		t.Fatalf("level 2 decision scheduled for %v; expected zero grace wait", q.Delegation.DeliverAt)
	}
	if queue, _ := cs.h.questionQueue(ctx, false, ""); len(queue) != 0 {
		t.Fatalf("level 2 question should not appear in Needs You, got %d", len(queue))
	}

	// The decision shows in the Decisions audit log.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/decisions", nil)
	if code != 200 || !strings.Contains(string(raw), q.SID) {
		t.Fatalf("GET /api/questions/decisions: %d %s", code, raw)
	}
}

func TestQuestionAutonomyPrecedenceTicketProjectFleet(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Create project via API with no override (inherits fleet).
	code, raw := cs.api(t, http.MethodPost, "/api/projects", map[string]any{
		"name": "Precedence Project",
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /api/projects: %d %s", code, raw)
	}
	var proj store.Project
	if err := json.Unmarshal(raw, &proj); err != nil {
		t.Fatal(err)
	}

	// Create ticket via API with no override (inherits project -> fleet).
	code, raw = cs.api(t, http.MethodPost, "/api/tickets", map[string]any{
		"project_id": proj.ID,
		"kind":       store.TicketKindFeature,
		"title":      "Precedence Ticket",
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /api/tickets: %d %s", code, raw)
	}
	var tk store.Ticket
	if err := json.Unmarshal(raw, &tk); err != nil {
		t.Fatal(err)
	}

	// Invalid ticket autonomy is rejected with 400.
	if code, _ := cs.api(t, http.MethodPatch, "/api/tickets/"+tk.ID, map[string]any{
		"autonomy": map[string]any{"question_autonomy": "warp_speed"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ticket question_autonomy, got %d", code)
	}

	chat := store.ChatSession{
		ID:           "chat-prec",
		Title:        "Precedence chat",
		Backend:      store.ChatBackendAgent,
		Agent:        "codex",
		TicketID:     tk.ID,
		ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	newQ := func(prompt string) store.Question {
		t.Helper()
		q, _, err := cs.h.createOrReuseQuestion(ctx, chat, store.Question{
			ChatID:         chat.ID,
			Kind:           store.QuestionKindQuestion,
			Source:         store.QuestionSourceAskUser,
			Prompt:         prompt,
			Category:       "routine",
			Recommendation: "option_1",
			Rationale:      "Safe default",
			Options: []store.QuestionOption{
				{ID: "option_1", Label: "Yes", Recommended: true},
				{ID: "option_2", Label: "No"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}

	// 1. Default fleet=manual, project="", ticket="" -> effective manual.
	q1 := newQ("Default fleet manual?")
	if lvl, s := cs.h.effectiveQuestionAutonomy(ctx, q1); lvl != store.QuestionAutonomyManual || s.DelegationGraceSeconds != 600 {
		t.Fatalf("step 1: got level=%q grace=%d, want manual/600", lvl, s.DelegationGraceSeconds)
	}

	// 2. Fleet=auto_override (with default 600s grace), project="", ticket="" -> effective auto_override & ~10m countdown.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyAutoOverride,
	}); code != 200 {
		t.Fatalf("PUT fleet auto_override: %d %s", code, raw)
	}
	before := time.Now()
	q2 := newQ("Fleet auto_override 10m?")
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, q2); lvl != store.QuestionAutonomyAutoOverride {
		t.Fatalf("step 2: got %q, want auto_override", lvl)
	}
	cs.h.afterQuestionCreated(q2)
	q2After, err := cs.st.GetQuestion(ctx, q2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if q2After.Status != store.QuestionDelegated || q2After.Delegation == nil || q2After.Delegation.DeliverAt == nil {
		t.Fatalf("step 2: expected delegated countdown, got status=%s deleg=%+v", q2After.Status, q2After.Delegation)
	}
	rem := q2After.Delegation.DeliverAt.Sub(before)
	if rem < 590*time.Second || rem > 610*time.Second {
		t.Fatalf("step 2: expected ~600s (10m) grace DeliverAt, got %v", rem)
	}

	// 3. Project=full_autopilot overrides fleet=auto_override.
	if code, raw := cs.api(t, http.MethodPatch, "/api/projects/"+proj.ID, map[string]any{
		"autonomy": map[string]any{"question_autonomy": store.QuestionAutonomyFullAutopilot},
	}); code != 200 {
		t.Fatalf("PATCH project full_autopilot: %d %s", code, raw)
	}
	q3 := newQ("Project full_autopilot?")
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, q3); lvl != store.QuestionAutonomyFullAutopilot {
		t.Fatalf("step 3: project full_autopilot should beat fleet auto_override, got %q", lvl)
	}

	// 4. Ticket=manual overrides project=full_autopilot and fleet=auto_override.
	if code, raw := cs.api(t, http.MethodPatch, "/api/tickets/"+tk.ID, map[string]any{
		"autonomy": map[string]any{"question_autonomy": store.QuestionAutonomyManual},
	}); code != 200 {
		t.Fatalf("PATCH ticket manual: %d %s", code, raw)
	}
	q4 := newQ("Ticket manual overrides project?")
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, q4); lvl != store.QuestionAutonomyManual {
		t.Fatalf("step 4: ticket manual should beat project full_autopilot, got %q", lvl)
	}
	cs.h.afterQuestionCreated(q4)
	q4After, _ := cs.st.GetQuestion(ctx, q4.ID)
	if q4After.Status != store.QuestionOpen || q4After.Delegation != nil {
		t.Fatalf("step 4: ticket manual must stay open with no delegation, got status=%s deleg=%+v", q4After.Status, q4After.Delegation)
	}

	// 5. Ticket=auto_override overrides project=manual and fleet=manual.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyManual,
	}); code != 200 {
		t.Fatalf("PUT fleet manual: %d %s", code, raw)
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/projects/"+proj.ID, map[string]any{
		"autonomy": map[string]any{"question_autonomy": store.QuestionAutonomyManual},
	}); code != 200 {
		t.Fatalf("PATCH project manual: %d %s", code, raw)
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/tickets/"+tk.ID, map[string]any{
		"autonomy": map[string]any{"question_autonomy": store.QuestionAutonomyAutoOverride},
	}); code != 200 {
		t.Fatalf("PATCH ticket auto_override: %d %s", code, raw)
	}
	q5 := newQ("Ticket auto_override overrides manual?")
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, q5); lvl != store.QuestionAutonomyAutoOverride {
		t.Fatalf("step 5: ticket auto_override should beat project/fleet manual, got %q", lvl)
	}
}

func TestQuestionAutonomyIndependentFromSessionPermissionMode(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Part A: Session in Auto permission mode + default fleet Question Autopilot (manual).
	// Non-permission questions (ask_user, native elicitation, prose) MUST stay open with zero
	// countdown and zero auto-answering, while permission prompts get the 90s Auto countdown.
	chatAuto := store.ChatSession{
		ID:           "chat-indep-auto",
		Title:        "Auto session",
		Backend:      store.ChatBackendAgent,
		Agent:        "claude",
		ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, chatAuto); err != nil {
		t.Fatal(err)
	}

	qAsk, _, err := cs.h.createOrReuseQuestion(ctx, chatAuto, store.Question{
		ChatID:         chatAuto.ID,
		Kind:           store.QuestionKindQuestion,
		Source:         store.QuestionSourceAskUser,
		Prompt:         "Choose API pagination style?",
		Recommendation: "option_1",
		Rationale:      "Cursor pagination scales better",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Cursor", Recommended: true},
			{ID: "option_2", Label: "Offset"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.afterQuestionCreated(qAsk)
	qAskAfter, _ := cs.st.GetQuestion(ctx, qAsk.ID)
	if qAskAfter.Status != store.QuestionOpen || qAskAfter.Delegation != nil || qAskAfter.Answer != nil {
		t.Fatalf("Auto session must NOT auto-answer manual ask_user question: status=%s deleg=%+v ans=%+v", qAskAfter.Status, qAskAfter.Delegation, qAskAfter.Answer)
	}

	qProse, _, err := cs.h.createOrReuseQuestion(ctx, chatAuto, store.Question{
		ChatID:    chatAuto.ID,
		Kind:      store.QuestionKindQuestion,
		Source:    store.QuestionSourceProse,
		Prompt:    "Should I proceed with refactoring?",
		AllowText: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.h.afterQuestionCreated(qProse)
	qProseAfter, _ := cs.st.GetQuestion(ctx, qProse.ID)
	if qProseAfter.Status != store.QuestionOpen || qProseAfter.Delegation != nil || qProseAfter.Answer != nil {
		t.Fatalf("Auto session must NOT auto-answer manual prose question: status=%s deleg=%+v", qProseAfter.Status, qProseAfter.Delegation)
	}

	permAutoID := cs.h.questionForElicitation(ctx, chatAuto, &protocol.AgentElicitation{
		ID:    "perm-in-auto",
		Kind:  protocol.ElicitPermission,
		Title: "Run go test ./...",
		Options: []protocol.AgentElicitationOption{
			{ID: "once", Label: "Allow once", Kind: "allow_once"},
			{ID: "deny", Label: "Deny", Kind: "reject_once"},
		},
	})
	permAuto, _ := cs.st.GetQuestion(ctx, permAutoID)
	if permAuto.Status != store.QuestionDelegated || permAuto.Delegation == nil || permAuto.Delegation.Source != QuestionAnswerSourceAutoPermission {
		t.Fatalf("Auto session permission prompt should use auto_permission countdown: status=%s deleg=%+v", permAuto.Status, permAuto.Delegation)
	}

	// Part B: Session in Ask permission mode + fleet Question Autopilot full_autopilot (and auto_delegate=["permission"]).
	// Permission prompts MUST stay open with zero countdown and zero auto-answering,
	// while non-permission questions follow full_autopilot!
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyFullAutopilot,
		"answer_source":  QuestionAnswerSourceRecommendation,
		"auto_delegate":  []string{"permission", "routine"},
	}); code != 200 {
		t.Fatalf("PUT full_autopilot: %d %s", code, raw)
	}

	chatAsk := store.ChatSession{
		ID:           "chat-indep-ask",
		Title:        "Ask session",
		Backend:      store.ChatBackendAgent,
		Agent:        "claude",
		ApprovalMode: protocol.ApprovalModeAsk,
	}
	if err := cs.st.CreateChatSession(ctx, chatAsk); err != nil {
		t.Fatal(err)
	}

	permAskID := cs.h.questionForElicitation(ctx, chatAsk, &protocol.AgentElicitation{
		ID:    "perm-in-ask",
		Kind:  protocol.ElicitPermission,
		Title: "Edit main.go",
		Options: []protocol.AgentElicitationOption{
			{ID: "once", Label: "Allow once", Kind: "allow_once", Recommended: true},
			{ID: "deny", Label: "Deny", Kind: "reject_once"},
		},
	})
	permAsk, _ := cs.st.GetQuestion(ctx, permAskID)
	if permAsk.Status != store.QuestionOpen || permAsk.Delegation != nil || permAsk.Answer != nil {
		t.Fatalf("full_autopilot must NEVER auto-approve Ask-mode permission prompt: status=%s deleg=%+v ans=%+v", permAsk.Status, permAsk.Delegation, permAsk.Answer)
	}
	if lvl, _ := cs.h.effectiveQuestionAutonomy(ctx, permAsk); lvl != store.QuestionAutonomyManual {
		t.Fatalf("effectiveQuestionAutonomy for permission prompt must always be manual, got %q", lvl)
	}
	if cs.h.autoDelegates(ctx, permAsk) {
		t.Fatal("autoDelegates must always return false for permission prompts")
	}
	if _, ok := cs.h.tryImmediateAutopilot(ctx, permAsk, true); ok {
		t.Fatal("tryImmediateAutopilot must always return false for permission prompts")
	}

	// Non-permission question in the same Ask session DOES follow Question Autopilot (full_autopilot).
	qAskAuto, _, err := cs.h.createOrReuseQuestion(ctx, chatAsk, store.Question{
		ChatID:         chatAsk.ID,
		Kind:           store.QuestionKindQuestion,
		Source:         store.QuestionSourceAskUser,
		Prompt:         "Use table-driven tests?",
		Category:       "routine",
		Recommendation: "option_1",
		Rationale:      "Idiomatic Go",
		Options: []store.QuestionOption{
			{ID: "option_1", Label: "Yes", Recommended: true},
			{ID: "option_2", Label: "No"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if answered, ok := cs.h.tryImmediateAutopilot(ctx, qAskAuto, true); !ok || answered.Status != store.QuestionAnswered {
		t.Fatalf("non-permission question in Ask session should follow full_autopilot: ok=%v status=%s", ok, answered.Status)
	}
}
