package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestAutoPermOptionSelection(t *testing.T) {
	t.Parallel()

	// Prefers allow_once even when allow_always comes first.
	opts1 := []store.QuestionOption{
		{ID: "opt_always", Label: "Allow always", Kind: "allow_always"},
		{ID: "opt_once", Label: "Allow once", Kind: "allow_once"},
		{ID: "opt_deny", Label: "Deny", Kind: "reject_once"},
	}
	if got := autoPermissionOption(opts1); got == nil || got.ID != "opt_once" {
		t.Fatalf("expected allow_once option, got %+v", got)
	}

	// Falls back to allow_always when allow_once is absent.
	opts2 := []store.QuestionOption{
		{ID: "opt_deny", Label: "Reject", Kind: "reject_once"},
		{ID: "opt_always", Label: "Allow always", Kind: "allow_always"},
	}
	if got := autoPermissionOption(opts2); got == nil || got.ID != "opt_always" {
		t.Fatalf("expected allow_always fallback option, got %+v", got)
	}

	// Labels are never guessed at: options without kinds have no auto choice.
	opts3 := []store.QuestionOption{
		{ID: "allow_once", Label: "Allow always"},
		{ID: "opt_once", Label: "Allow this command"},
		{ID: "opt_deny", Label: "Yes"},
	}
	if got := autoPermissionOption(opts3); got != nil {
		t.Fatalf("expected no option without kinds, got %+v", got)
	}

	// Returns nil if only reject options exist.
	opts4 := []store.QuestionOption{
		{ID: "opt_deny", Label: "Deny", Kind: "reject_once"},
	}
	if got := autoPermissionOption(opts4); got != nil {
		t.Fatalf("expected nil when no allow option exists, got %+v", got)
	}
}

func TestAutoPermDefault90sAndAllowOnceDelivery(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Create an Auto-mode chat (default approval mode) on a connected machine.
	w := cs.connectAgentWorker(t, "worker-auto-90", "auto-box", claudeAccount("claude", true))
	chat := store.ChatSession{
		ID:           "chat-auto-90",
		Title:        "Auto 90s chat",
		Backend:      store.ChatBackendAgent,
		WorkerID:     "worker-auto-90",
		Agent:        "claude",
		ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	// Emit permission elicitation with allow_always listed BEFORE allow_once.
	before := time.Now()
	qid := cs.h.questionForElicitation(ctx, chat, &protocol.AgentElicitation{
		ID:    "perm-90",
		Kind:  protocol.ElicitPermission,
		Title: "Run go test ./...",
		Options: []protocol.AgentElicitationOption{
			{ID: "always", Label: "Allow always", Kind: "allow_always"},
			{ID: "once", Label: "Allow once", Kind: "allow_once"},
			{ID: "deny", Label: "Deny", Kind: "reject_once"},
		},
	})
	if qid == "" {
		t.Fatal("questionForElicitation returned empty id")
	}

	q, err := cs.st.GetQuestion(ctx, qid)
	if err != nil {
		t.Fatal(err)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil {
		t.Fatalf("expected delegated countdown state, got status=%s deleg=%+v", q.Status, q.Delegation)
	}
	if q.Delegation.State != store.DelegationDecided || !q.Delegation.Auto || q.Delegation.Source != QuestionAnswerSourceAutoPermission {
		t.Fatalf("unexpected delegation metadata: %+v", q.Delegation)
	}
	if q.Delegation.OptionID != "once" {
		t.Fatalf("expected allow_once option %q, got %q", "once", q.Delegation.OptionID)
	}
	if q.Delegation.DeliverAt == nil {
		t.Fatal("expected DeliverAt to be set")
	}
	remaining := q.Delegation.DeliverAt.Sub(before)
	if remaining < 85*time.Second || remaining > 95*time.Second {
		t.Fatalf("expected ~90s DeliverAt, got %v", remaining)
	}

	// Design/product question in the same Auto chat must NEVER trigger Auto permission countdown.
	designQID := cs.h.questionForElicitation(ctx, chat, &protocol.AgentElicitation{
		ID:    "design-q",
		Kind:  protocol.ElicitQuestion,
		Title: "Should we use Postgres or SQLite?",
		Options: []protocol.AgentElicitationOption{
			{ID: "allow_once", Label: "Allow once", Kind: "allow_once"},
			{ID: "reject", Label: "No", Kind: "reject_once"},
		},
	})
	designQ, err := cs.st.GetQuestion(ctx, designQID)
	if err != nil || designQ.Status != store.QuestionOpen || designQ.Delegation != nil {
		t.Fatalf("design question must never get Auto permission countdown: %+v err=%v", designQ, err)
	}

	// Now verify actual delivery when countdown expires (using short test override).
	cs.h.questions.mu.Lock()
	cs.h.questions.autoPermTimeoutOverride = 80 * time.Millisecond
	cs.h.questions.mu.Unlock()

	fastQID := cs.h.questionForElicitation(ctx, chat, &protocol.AgentElicitation{
		ID:    "perm-fast",
		Kind:  protocol.ElicitPermission,
		Title: "Run npm test",
		Options: []protocol.AgentElicitationOption{
			{ID: "always", Label: "Allow always", Kind: "allow_always"},
			{ID: "once", Label: "Allow once", Kind: "allow_once"},
			{ID: "deny", Label: "Deny", Kind: "reject_once"},
		},
	})

	waitFor(t, 3*time.Second, "auto permission delivered", func() bool {
		item, err := cs.st.GetQuestion(ctx, fastQID)
		return err == nil &&
			item.Status == store.QuestionAnswered &&
			item.Answer != nil &&
			item.Answer.OptionID == "once" &&
			item.Answer.By.Actor == store.ActorSystem &&
			item.Answer.By.Source == QuestionAnswerSourceAutoPermission &&
			item.Delegation != nil &&
			item.Delegation.State == store.DelegationDelivered
	})
	resp, err := protocol.DecodePayload[protocol.AgentChatRespond](w.expect(protocol.MsgAgentChatRespond, 3*time.Second))
	if err != nil || resp.ElicitationID != "perm-fast" || resp.OptionID != "once" {
		t.Fatalf("the machine got %+v (err %v)", resp, err)
	}
}

func TestAutoPermOffAskPlanAndHardStopNeverAutoApprove(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	cs.h.questions.mu.Lock()
	cs.h.questions.autoPermTimeoutOverride = 50 * time.Millisecond
	cs.h.questions.mu.Unlock()

	permOpts := []protocol.AgentElicitationOption{
		{ID: "once", Label: "Allow once", Kind: "allow_once"},
		{ID: "deny", Label: "Deny", Kind: "reject_once"},
	}

	// 1. Ask mode: never auto-approves.
	chatAsk := store.ChatSession{
		ID: "chat-ask", Title: "Ask chat", Backend: store.ChatBackendAgent, Agent: "claude",
		ApprovalMode: protocol.ApprovalModeAsk,
	}
	// 2. Plan mode: never auto-approves.
	chatPlan := store.ChatSession{
		ID: "chat-plan", Title: "Plan chat", Backend: store.ChatBackendAgent, Agent: "claude",
		ApprovalMode: protocol.ApprovalModePlan,
	}
	// 3. Auto mode: used for HardStop and Off tests.
	chatAuto := store.ChatSession{
		ID: "chat-auto-guard", Title: "Auto guard chat", Backend: store.ChatBackendAgent, Agent: "claude",
		ApprovalMode: protocol.ApprovalModeAuto,
	}
	for _, c := range []store.ChatSession{chatAsk, chatPlan, chatAuto} {
		if err := cs.st.CreateChatSession(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	// Emit in Ask mode.
	cs.h.questionForElicitation(ctx, chatAsk, &protocol.AgentElicitation{ID: "p-ask", Kind: protocol.ElicitPermission, Title: "Run ls", Options: permOpts})
	// Emit in Plan mode.
	cs.h.questionForElicitation(ctx, chatPlan, &protocol.AgentElicitation{ID: "p-plan", Kind: protocol.ElicitPermission, Title: "Edit file", Options: permOpts})
	// Emit HardStop in Auto mode.
	cs.h.questionForElicitation(ctx, chatAuto, &protocol.AgentElicitation{
		ID:             "p-hardstop",
		Kind:           protocol.ElicitPermission,
		Title:          "Run sudo rm -rf /etc",
		HardStop:       true,
		HardStopReason: "privilege escalation (sudo)",
		Options:        permOpts,
	})

	// Turn Auto permission countdown Off (0) and emit normal permission in Auto mode.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"auto_permission_timeout_seconds": 0,
		"delegation_grace_seconds":        30,
	}); code != 200 {
		t.Fatalf("PUT Off: %d %s", code, raw)
	}
	cs.h.questionForElicitation(ctx, chatAuto, &protocol.AgentElicitation{ID: "p-off", Kind: protocol.ElicitPermission, Title: "Run go build", Options: permOpts})

	// The countdown is decided as each question is created: a hub-side auto-approval
	// needs an armed delivery timer, and none is.
	if n := armedDelegations(cs.h); n != 0 {
		t.Fatalf("%d auto-approval countdowns armed", n)
	}

	checkOpen := func(chatID, elID string, wantHardStop bool, wantReason string) {
		t.Helper()
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range qs {
			if q.ElicitationID != elID {
				continue
			}
			if q.Status != store.QuestionOpen || q.Delegation != nil || q.Answer != nil {
				t.Fatalf("%s must stay open with no delegation/answer; got status=%s deleg=%+v ans=%+v", elID, q.Status, q.Delegation, q.Answer)
			}
			if q.HardStop != wantHardStop || q.HardStopReason != wantReason {
				t.Fatalf("%s hard_stop mismatch: got (%v, %q), want (%v, %q)", elID, q.HardStop, q.HardStopReason, wantHardStop, wantReason)
			}
			return
		}
		t.Fatalf("question for %s not found", elID)
	}

	// And a countdown firing for any of them (as one would after the 50ms) answers none.
	for _, chatID := range []string{chatAsk.ID, chatPlan.ID, chatAuto.ID} {
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chatID, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range qs {
			cs.h.deliverDelegation(ctx, q.ID)
		}
	}

	checkOpen(chatAsk.ID, "p-ask", false, "")
	checkOpen(chatPlan.ID, "p-plan", false, "")
	checkOpen(chatAuto.ID, "p-hardstop", true, "privilege escalation (sudo)")
	checkOpen(chatAuto.ID, "p-off", false, "")
}

// armedDelegations counts the hub's pending delegation delivery timers.
func armedDelegations(h *Hub) int {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	return len(h.questions.timers)
}

// delegationArmed reports whether question id has a pending delivery timer.
func delegationArmed(h *Hub, id string) bool {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	return h.questions.timers[id] != nil
}

// disarmDelegation stops question id's pending delivery timer, so the test fires the
// delivery itself (deliverDelegation, what the timer runs).
func disarmDelegation(h *Hub, id string) {
	h.questions.mu.Lock()
	defer h.questions.mu.Unlock()
	h.stopDelegationTimer(id)
}

func TestHoldAndResumeHubSideDelivery(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	// Long enough that no countdown fires by itself: the test fires them (what the
	// timer runs) where the deadline would have passed.
	cs.h.questions.mu.Lock()
	cs.h.questions.autoPermTimeoutOverride = time.Hour
	cs.h.questions.mu.Unlock()

	cs.connectAgentWorker(t, "worker-hold", "hold-box", claudeAccount("claude", true))
	chat := store.ChatSession{
		ID: "chat-hold", Title: "Hold chat", Backend: store.ChatBackendAgent, WorkerID: "worker-hold", Agent: "claude",
		ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}

	qid := cs.h.questionForElicitation(ctx, chat, &protocol.AgentElicitation{
		ID:    "perm-hold",
		Kind:  protocol.ElicitPermission,
		Title: "Run git commit",
		Options: []protocol.AgentElicitationOption{
			{ID: "once", Label: "Allow once", Kind: "allow_once"},
			{ID: "deny", Label: "Deny", Kind: "reject_once"},
		},
	})
	if qid == "" {
		t.Fatal("questionForElicitation returned empty id")
	}

	q, err := cs.st.GetQuestion(ctx, qid)
	if err != nil {
		t.Fatal(err)
	}
	if q.Status != store.QuestionDelegated || q.Delegation == nil || q.Delegation.DeliverAt == nil {
		t.Fatalf("expected active countdown, got status=%s deleg=%+v", q.Status, q.Delegation)
	}

	if !delegationArmed(cs.h, q.ID) {
		t.Fatal("no countdown armed")
	}

	// Hold via REST API before the deadline.
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/hold", map[string]any{})
	if code != 200 {
		t.Fatalf("POST /hold: %d %s", code, raw)
	}
	var heldView QuestionView
	if err := json.Unmarshal(raw, &heldView); err != nil {
		t.Fatal(err)
	}
	if heldView.Delegation == nil || heldView.Delegation.HeldAt == nil || heldView.Delegation.HeldRemainingMS <= 0 {
		t.Fatalf("expected HeldAt and HeldRemainingMS > 0, got %+v", heldView.Delegation)
	}

	// The hold disarms the countdown; and were it to fire past the original deadline, the
	// hub MUST NOT deliver while held.
	if delegationArmed(cs.h, q.ID) {
		t.Fatal("the countdown is still armed while held")
	}
	cs.h.deliverDelegation(ctx, q.ID)
	cur, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != store.QuestionDelegated || cur.Answer != nil || cur.Delegation == nil || cur.Delegation.HeldAt == nil {
		t.Fatalf("held question must not auto-deliver past original deadline: status=%s deleg=%+v ans=%+v", cur.Status, cur.Delegation, cur.Answer)
	}

	// Simulate hub restart recovery: resumeDelegations must NOT re-arm held questions.
	cs.h.resumeDelegations(ctx)
	if delegationArmed(cs.h, q.ID) {
		t.Fatal("resumeDelegations re-armed a held question")
	}
	cur, _ = cs.st.GetQuestion(ctx, q.ID)
	if cur.Status != store.QuestionDelegated || cur.Answer != nil {
		t.Fatalf("resumeDelegations must not deliver a held question: status=%s ans=%+v", cur.Status, cur.Answer)
	}

	// Resume via REST API — clears HeldAt, computes new DeliverAt, and completes delivery.
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/resume", map[string]any{})
	if code != 200 {
		t.Fatalf("POST /resume: %d %s", code, raw)
	}
	var resumedView QuestionView
	if err := json.Unmarshal(raw, &resumedView); err != nil {
		t.Fatal(err)
	}
	if resumedView.Delegation == nil || resumedView.Delegation.HeldAt != nil || resumedView.Delegation.HeldRemainingMS != 0 || resumedView.Delegation.DeliverAt == nil {
		t.Fatalf("expected HeldAt cleared and new DeliverAt set on resume, got %+v", resumedView.Delegation)
	}
	if !delegationArmed(cs.h, q.ID) {
		t.Fatal("resume did not re-arm the countdown")
	}
	// The remaining time runs out.
	disarmDelegation(cs.h, q.ID)
	cs.h.deliverDelegation(ctx, q.ID)

	waitFor(t, 10*time.Second, "resumed question delivered", func() bool {
		after, err := cs.st.GetQuestion(ctx, q.ID)
		return err == nil &&
			after.Status == store.QuestionAnswered &&
			after.Answer != nil &&
			after.Answer.OptionID == "once" &&
			after.Delegation != nil &&
			after.Delegation.State == store.DelegationDelivered
	})

	// Holding an already-answered question returns 409 Conflict.
	code, _ = cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/hold", map[string]any{})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 when holding answered question, got %d", code)
	}
}

// A Hold that lands while a fired countdown captures its decision checkpoint stops the
// answer: the countdown re-checks the question before it answers.
func TestHoldDuringDecisionCheckpointStopsTheAnswer(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	// The test fires the countdown itself, to know when its delivery attempt is over.
	cs.h.questions.mu.Lock()
	cs.h.questions.autoPermTimeoutOverride = time.Hour
	cs.h.questions.mu.Unlock()
	w := cs.connectAgentWorker(t, "worker-hold-cp", "hold-cp-box", claudeAccount("claude", true))
	chat := store.ChatSession{
		ID: "chat-hold-cp", Title: "Hold during checkpoint", Backend: store.ChatBackendAgent, WorkerID: "worker-hold-cp",
		Agent: "claude", Cwd: t.TempDir(), ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, chat); err != nil {
		t.Fatal(err)
	}
	qid := cs.h.questionForElicitation(ctx, chat, &protocol.AgentElicitation{
		ID: "perm-hold-cp", Kind: protocol.ElicitPermission, Title: "Run git push",
		Options: []protocol.AgentElicitationOption{{ID: "once", Label: "Allow once", Kind: "allow_once"}, {ID: "deny", Label: "Deny", Kind: "reject_once"}},
	})
	q, err := cs.st.GetQuestion(ctx, qid)
	if err != nil || q.Status != store.QuestionDelegated {
		t.Fatalf("the countdown %+v (err %v)", q, err)
	}

	// The countdown fires and asks for a checkpoint; the user holds before it is back.
	disarmDelegation(cs.h, qid)
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		cs.h.deliverDelegation(ctx, qid)
	}()
	req := w.expect(protocol.MsgCheckpointCreate, 10*time.Second)
	if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/hold", map[string]any{}); code != http.StatusOK {
		t.Fatalf("POST /hold: %d %s", code, raw)
	}
	w.sendWithID(protocol.MsgCheckpointCreateResult, req.ID, protocol.CheckpointCreateResult{OK: true, Ref: "refs/syre/decisions/" + q.SID, SHA: "abc"})

	select {
	case <-delivered:
	case <-time.After(30 * time.Second):
		t.Fatal("the countdown's delivery did not finish")
	}
	cur, _ := cs.st.GetQuestion(ctx, qid)
	if cur.Status != store.QuestionDelegated || cur.Answer != nil || cur.Delegation == nil || cur.Delegation.HeldAt == nil {
		t.Fatalf("a held question was answered: status=%s answer=%+v delegation=%+v", cur.Status, cur.Answer, cur.Delegation)
	}
}
