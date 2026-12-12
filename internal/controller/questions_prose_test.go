package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

func TestProseQuestionLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose", "prose-box", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose test"})
	// The worker here is scripted message by message: the classifier's own one-shot chat
	// would arrive between the ones it expects.
	set := cs.h.questions.Settings(ctx)
	set.ProseClassifier = question.ProseClassifierOff
	if _, err := cs.h.questions.SaveSettings(ctx, set); err != nil {
		t.Fatal(err)
	}

	// 1. A turn ending with a prose question (even followed by reasoning) creates a Needs-you prose question.
	turn1 := "turn-prose-1"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn1,
		Text:   "Should I continue? I think it is the correct thing to do.",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn1,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if err != nil || len(qs) != 1 {
		t.Fatalf("expected 1 open prose question, got %d (err=%v)", len(qs), err)
	}
	q := qs[0]
	if q.Source != store.QuestionSourceProse || q.Prompt != "Should I continue?" || !q.AllowText {
		t.Fatalf("unexpected prose question: %+v", q)
	}
	if !strings.Contains(q.Context, "I think it is the correct thing to do.") {
		t.Fatalf("expected context to carry reasoning, got %q", q.Context)
	}
	if q.Category != "prose:question_mark:confirm:routine:deterministic" {
		t.Fatalf("category = %q, want prose:question_mark:confirm", q.Category)
	}
	if len(q.Options) != 2 || q.Options[0].ID != "go_ahead" || !q.Options[0].Recommended || q.Options[1].ID != "no" {
		t.Fatalf("a confirm's options = %+v", q.Options)
	}
	view := cs.h.questions.View(ctx, cs.h.questions.NewViewContext(), q, false)
	if view.TurnID != turn1 {
		t.Fatalf("view.TurnID = %q, want %q", view.TurnID, turn1)
	}
	if view.ProseShape != question.ProseShapeConfirm || view.ProseRule != "question_mark" {
		t.Fatalf("view rule %q shape %q", view.ProseRule, view.ProseShape)
	}

	// 2. Sending a direct user reply in the chat auto-closes the prose question as answered (delivered via chat).
	cs.send(t, chat, "Yes, go ahead")
	gotQ, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotQ.Status != store.QuestionAnswered || gotQ.Answer == nil || gotQ.Answer.Delivery != store.DeliveryChat || gotQ.Answer.DeliveredAt == nil {
		t.Fatalf("expected prose question auto-answered via chat, got status=%q answer=%+v", gotQ.Status, gotQ.Answer)
	}
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	_ = w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)

	// 3. A second turn with a prose question answered via the REST API delivers the reply as a normal chat turn.
	turn2 := "turn-prose-2"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn2,
		Text:   "Let me know how you'd like to proceed.",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn2,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, _ = cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if len(qs) != 1 || qs[0].Category != "prose:handoff_phrase:open:routine:deterministic" || len(qs[0].Options) != 1 || qs[0].Options[0].ID != "you_decide" {
		t.Fatalf("expected 1 handoff prose question, got %+v", qs)
	}
	q2 := qs[0]

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q2.ID+"/answer", map[string]any{"text": "Proceed with option 1"})
	var answered question.View
	_ = json.Unmarshal(raw, &answered)
	if code != http.StatusOK || answered.Status != store.QuestionAnswered || answered.Answer == nil || answered.Answer.Delivery != store.DeliveryChat {
		t.Fatalf("answer API: code=%d raw=%s", code, raw)
	}
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	promptEnv := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	promptPayload, err := protocol.DecodePayload[protocol.AgentChatPrompt](promptEnv)
	if err != nil || promptPayload.Text != "Proceed with option 1" {
		t.Fatalf("expected chat prompt with user answer, got %+v (err=%v)", promptPayload, err)
	}

	// 4. Dismissing a prose question closes it as dismissed without messaging the agent and updates metrics.
	turn3 := "turn-prose-3"
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:   protocol.EventMessage,
		TurnID: turn3,
		Text:   "The cache is warm now. What should the TTL be?",
	}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		TurnID:     turn3,
		StopReason: "end_turn",
	}, hubchat.EmitOpts{})

	qs, _ = cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if len(qs) != 1 {
		t.Fatalf("expected 1 open prose question, got %d", len(qs))
	}
	q3 := qs[0]
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+q3.ID+"/dismiss", nil)
	var dismissed question.View
	_ = json.Unmarshal(raw, &dismissed)
	if code != http.StatusOK || dismissed.Status != store.QuestionDismissed {
		t.Fatalf("dismiss API: code=%d raw=%s", code, raw)
	}

	code, raw = cs.api(t, http.MethodGet, "/api/questions/metrics?days=7", nil)
	var metrics question.Metrics
	_ = json.Unmarshal(raw, &metrics)
	if code != http.StatusOK || metrics.ProseDetected != 3 || metrics.ProseDismissed != 1 {
		t.Fatalf("metrics: code=%d prose_detected=%d prose_dismissed=%d raw=%s", code, metrics.ProseDetected, metrics.ProseDismissed, raw)
	}

	// 5. Explicit ask_user questions cannot be dismissed, and suppress duplicate prose detection.
	askQ, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Pick a branch?", AllowText: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+askQ.ID+"/dismiss", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 dismissing ask_user question, got %d (%s)", code, raw)
	}
	// A turn_end while ask_user is open must not create a second prose question.
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "turn-4", Text: "Which branch should I use?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "turn-4", StopReason: "end_turn"}, hubchat.EmitOpts{})
	openQs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if len(openQs) != 1 || openQs[0].ID != askQ.ID {
		t.Fatalf("expected only the existing ask_user question to remain open, got %+v", openQs)
	}

	// 6. Cancelled turns and hidden side-conversation chats never create prose questions.
	chat2 := cs.createChat(t, map[string]any{"title": "cancel test"})
	cs.h.emitChatEvent(ctx, chat2.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "tc", Text: "Want me to go ahead?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat2.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "tc", StopReason: "canceled"}, hubchat.EmitOpts{})
	if open2, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat2.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}}); len(open2) != 0 {
		t.Fatalf("cancelled turn should not create prose question, got %+v", open2)
	}

	hidden := store.ChatSession{
		ID: "chat-hidden-prose", Backend: store.ChatBackendAgent, WorkerID: "worker-prose",
		Agent: "claude", AccountID: "claude", QuestionID: askQ.ID,
	}
	if err := cs.st.CreateChatSession(ctx, hidden); err != nil {
		t.Fatal(err)
	}
	cs.h.emitChatEvent(ctx, hidden.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "th", Text: "Want me to explain more?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, hidden.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "th", StopReason: "end_turn"}, hubchat.EmitOpts{})
	if openH, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: hidden.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}}); len(openH) != 0 {
		t.Fatalf("hidden side-conversation chat should not create prose question, got %+v", openH)
	}

	// 7. Abandoned ask_user questions can be dismissed via the API without incrementing prose_dismissed.
	abandonedQ, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Abandoned question to dismiss?", AllowText: true, Abandoned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = cs.api(t, http.MethodPost, "/api/questions/"+abandonedQ.ID+"/dismiss", nil)
	var dismissedAbandoned question.View
	_ = json.Unmarshal(raw, &dismissedAbandoned)
	if code != http.StatusOK || dismissedAbandoned.Status != store.QuestionDismissed {
		t.Fatalf("dismiss abandoned ask_user: code=%d raw=%s", code, raw)
	}
	code, raw = cs.api(t, http.MethodGet, "/api/questions/metrics?days=7", nil)
	var metricsAfter question.Metrics
	_ = json.Unmarshal(raw, &metricsAfter)
	if code != http.StatusOK || metricsAfter.ProseDismissed != 1 {
		t.Fatalf("abandoned ask_user dismiss should not increment prose_dismissed: %+v", metricsAfter)
	}

	// 8. Sending a user message in the chat auto-expires abandoned ask_user questions,
	// while leaving active (non-abandoned) ask_user questions open.
	abandonedQ2, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID: chat.ID, WorkerID: chat.WorkerID, Agent: chat.Agent,
		Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser,
		Prompt: "Abandoned question before user message?", AllowText: true, Abandoned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs.send(t, chat, "Never mind, do something else")
	if got, _ := cs.st.GetQuestion(ctx, abandonedQ2.ID); got.Status != store.QuestionExpired {
		t.Fatalf("abandoned ask_user after user message: status=%q, want expired", got.Status)
	}
	if got, _ := cs.st.GetQuestion(ctx, askQ.ID); got.Status != store.QuestionOpen {
		t.Fatalf("active ask_user after user message: status=%q, want open", got.Status)
	}
}

// A prose question answered while its machine is offline is not shown delivered: the
// answer goes to the chat as a note once the machine is back.
func TestProseAnswerWhileOfflineGoesWhenTheMachineIsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose-off", "prose-off", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose offline"})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "t1", Text: "Should I continue?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "t1", StopReason: "end_turn"}, hubchat.EmitOpts{})
	qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if len(qs) != 1 || qs[0].Source != store.QuestionSourceProse {
		t.Fatalf("prose questions %+v", qs)
	}
	w.close()
	waitFor(t, 3*time.Second, "the machine offline", func() bool { return cs.h.workerConnFor(chat.WorkerID) == nil })

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+qs[0].ID+"/answer", map[string]any{"text": "Yes, continue"})
	if code != http.StatusOK {
		t.Fatalf("answer: %d %s", code, raw)
	}
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Status != store.QuestionAnswered || got.Answer == nil || got.Answer.DeliveredAt != nil {
		t.Fatalf("the answer while offline %+v", got.Answer)
	}

	// The chat goes idle again once its machine is back, and the answer goes to it then.
	w = cs.connectAgentWorker(t, "worker-prose-off", "prose-off", claudeAccount("claude", true))
	p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 5*time.Second))
	if err != nil || !strings.Contains(p.Text, "Yes, continue") {
		t.Fatalf("the next prompt %q (err %v)", p.Text, err)
	}
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Answer == nil || got.Answer.DeliveredAt == nil || got.Answer.Delivery != store.DeliveryNote {
		t.Fatalf("the answer after the next prompt %+v", got.Answer)
	}
}

// A turn Syre started (a pulse to an idle chat) is a new turn for a guessed question too:
// it has no user message, and its note expires the question; it is nobody's answer. A
// note that goes with a turn leaves the question open.
func TestProseQuestionExpiresWhenSyreStartsATurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	chat := cs.createChat(t, map[string]any{"title": "prose and a pulse"})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "t1", Text: "Should I continue?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "t1", StopReason: "end_turn"}, hubchat.EmitOpts{})
	qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if err != nil || len(qs) != 1 || qs[0].Source != store.QuestionSourceProse {
		t.Fatalf("expected 1 open prose question, got %+v (err=%v)", qs, err)
	}

	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: "t1", Text: "[Syre] steered in"}, hubchat.EmitOpts{})
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Status != store.QuestionOpen {
		t.Fatalf("after a note that starts no turn: status=%q, want open", got.Status)
	}

	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventSyreNote, TurnID: "t2", Text: "[SYRE PULSE | autopilot on | 14:32]", StartsTurn: true}, hubchat.EmitOpts{})
	got, err := cs.st.GetQuestion(ctx, qs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.QuestionExpired || got.Answer != nil {
		t.Fatalf("after a Syre-started turn: status=%q answer=%+v, want expired with no answer", got.Status, got.Answer)
	}
}

// A prose question's options answer it in one click: the reply the agent gets is Syre's
// sentence for the option ("Go ahead" quoting the agent's recommendation, a choice named
// by its label). A courtesy closer raises nothing. Under full autopilot a not-reversible
// ask (elevated stakes) is left with the user, and a routine one Syre read confidently
// is answered with the agent's own recommendation, in the same words.
func TestProseQuestionOptionsAnswerInOneClick(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose-opt", "prose-opt", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose options"})
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level": store.QuestionAutonomyFullAutopilot,
		"answer_source":  question.AnswerSourceRecommendation,
	}); code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, raw)
	}
	turn := func(id, text string) []store.Question {
		t.Helper()
		cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: id, Text: text}, hubchat.EmitOpts{})
		cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: id, StopReason: "end_turn"}, hubchat.EmitOpts{})
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen, store.QuestionDelegated}})
		if err != nil {
			t.Fatal(err)
		}
		return qs
	}
	answer := func(q store.Question, body map[string]any) string {
		t.Helper()
		if code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q.ID+"/answer", body); code != http.StatusOK {
			t.Fatalf("answer %v: %d %s", body, code, raw)
		}
		p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return p.Text
	}

	if qs := turn("t0", "All three services restart cleanly now. Does that make sense?"); len(qs) != 0 {
		t.Fatalf("a courtesy closer raised %+v", qs)
	}

	qs := turn("t1", "The three commits fix the same bug. I recommend squashing them before the merge. Want me to do that?")
	if len(qs) != 1 || qs[0].Category != "prose:question_mark:confirm:elevated:deterministic" || qs[0].Answer != nil || qs[0].Options[0].Consequence != "I recommend squashing them before the merge." ||
		qs[0].Status != store.QuestionOpen || qs[0].Delegation == nil || qs[0].Delegation.Stop != store.AutopilotStopNotReversible || qs[0].Delegation.DeliverAt != nil {
		t.Fatalf("confirm under autopilot: %+v", qs)
	}
	if got, want := answer(qs[0], map[string]any{"option_id": "go_ahead"}), "Yes, go ahead with what you recommended: “I recommend squashing them before the merge.”"; got != want {
		t.Fatalf("go-ahead reply = %q, want %q", got, want)
	}
	if got, _ := cs.st.GetQuestion(ctx, qs[0].ID); got.Status != store.QuestionAnswered || got.Answer == nil || got.Answer.OptionID != "go_ahead" || got.Answer.Delivery != store.DeliveryChat {
		t.Fatalf("answered confirm: %+v", got.Answer)
	}

	// A routine choice with a stated preference: autopilot answers it at once.
	if qs = turn("t2", "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A."); len(qs) != 0 {
		t.Fatalf("a confident routine choice was left pending under full autopilot: %+v", qs)
	}
	p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if err != nil || p.Text != "Go with: Option A: fast" {
		t.Fatalf("autopilot's reply = %q (err %v)", p.Text, err)
	}
	all, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Limit: 1})
	if err != nil || len(all) != 1 || all[0].Status != store.QuestionAnswered || all[0].Answer.By.Actor != store.ActorSystem || all[0].Answer.By.Source != "autopilot" ||
		all[0].Answer.OptionID != "option_1" || all[0].Delegation == nil || all[0].Delegation.Rule != store.AutopilotRuleProseConfidentRecommendation {
		t.Fatalf("autopilot's answer: %+v (err %v)", all, err)
	}

	// Under the manual level the same asks wait for a click.
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{"autonomy_level": store.QuestionAutonomyManual}); code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, raw)
	}
	qs = turn("t2b", "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A.")
	if len(qs) != 1 || qs[0].Category != "prose:question_mark:choice:routine:deterministic" || len(qs[0].Options) != 2 || !qs[0].Options[0].Recommended || qs[0].Recommendation != "option_1" || qs[0].Answer != nil {
		t.Fatalf("choice under the manual level: %+v", qs)
	}
	if got, want := answer(qs[0], map[string]any{"option_id": "option_2", "text": "and time it"}), "Go with: Option B: thorough\n\nand time it"; got != want {
		t.Fatalf("choice reply = %q, want %q", got, want)
	}

	qs = turn("t3", "The dry run finished without errors. Should I proceed?")
	if len(qs) != 1 {
		t.Fatalf("confirm: %+v", qs)
	}
	if got, want := answer(qs[0], map[string]any{"option_id": "no"}), "No, don't do that. Wait for my next instruction."; got != want {
		t.Fatalf("no reply = %q, want %q", got, want)
	}
}

// A prose question with options takes the side conversation like any question: a
// read-only fork answers, and the option's reply then goes to the chat with the
// conversation's summary.
func TestProseQuestionSideConversationThenOption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs, acct := mockFleet(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.send(t, chat, "hello")
	waitFor(t, 10*time.Second, "the first turn ended", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return s.Status.Idle() && s.AgentSessionID != "" && cs.h.chatTurnIdle(s)
	})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: "tp", Text: "I recommend squashing the commits before the merge. Want me to do that?"}, hubchat.EmitOpts{})
	cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: "tp", StopReason: protocol.StopEndTurn}, hubchat.EmitOpts{})
	q := cs.waitQuestion(t, chat.ID, "the prose confirm", func(x store.Question) bool {
		return x.Pending() && x.Category == "prose:question_mark:confirm:elevated:deterministic"
	})

	cs.postQuestion(t, q, "ask", map[string]any{"text": "Why squash them?"})
	q = cs.waitQuestion(t, chat.ID, "the fork answered", func(x store.Question) bool {
		return x.ID == q.ID && x.Thread != nil && x.Thread.Status == "idle"
	})
	if q.Thread.Answerer != store.AnswererFork {
		t.Fatalf("thread: %+v", q.Thread)
	}

	cs.postQuestion(t, q, "answer", map[string]any{"option_id": "go_ahead"})
	const reply = "Yes, go ahead with what you recommended: “I recommend squashing the commits before the merge.”\n\n(Side conversation summary: "
	waitFor(t, 20*time.Second, "the option's reply with the summary", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 5000)
		for _, e := range evs {
			var ev protocol.AgentChatEvent
			if e.Kind == protocol.EventUserMessage && json.Unmarshal([]byte(e.JSON), &ev) == nil && strings.HasPrefix(ev.Text, reply) {
				return true
			}
		}
		return false
	})
}

// The loop cap through the hub: autopilot's own reply is no word of the user's, so
// after the cap's count of automatic answers the next question stops with the reason on
// it; a message the user sends starts the count again.
func TestProseAutopilotLoopCapChecksIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-prose-cap", "prose-cap", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "prose loop cap"})
	if code, raw := cs.api(t, http.MethodPut, "/api/questions/settings", map[string]any{
		"autonomy_level":     store.QuestionAutonomyFullAutopilot,
		"answer_source":      question.AnswerSourceRecommendation,
		"autopilot_loop_cap": 1,
	}); code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, raw)
	}
	const ask = "Which approach do you prefer?\n\n- Option A: fast\n- Option B: thorough\n\nI recommend Option A."
	turn := func(id string) store.Question {
		t.Helper()
		cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, TurnID: id, Text: ask}, hubchat.EmitOpts{})
		cs.h.emitChatEvent(ctx, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: id, StopReason: "end_turn"}, hubchat.EmitOpts{})
		qs, err := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Limit: 1})
		if err != nil || len(qs) != 1 {
			t.Fatalf("turn %s: %+v (err %v)", id, qs, err)
		}
		return qs[0]
	}
	prompt := func() string {
		t.Helper()
		p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return p.Text
	}

	first := turn("t1")
	if first.Status != store.QuestionAnswered || first.Answer.By.Source != "autopilot" || prompt() != "Go with: Option A: fast" {
		t.Fatalf("the first question: status %s answer %+v", first.Status, first.Answer)
	}
	second := turn("t2")
	if second.ID == first.ID || second.Status != store.QuestionOpen || second.Answer != nil || second.Delegation == nil ||
		second.Delegation.Stop != store.AutopilotStopLoopCap || second.Delegation.Note != "Autopilot answered 1 in a row: checking in" {
		t.Fatalf("the second question: status %s answer %+v delegation %+v", second.Status, second.Answer, second.Delegation)
	}
	// The view the card reads carries the reason.
	code, raw := cs.api(t, http.MethodGet, "/api/questions/"+second.ID, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"stop":"loop_cap"`) || !strings.Contains(string(raw), "Autopilot answered 1 in a row: checking in") {
		t.Fatalf("GET question: %d %s", code, raw)
	}

	// The user writes to the session: that answers the waiting question, and the next
	// one is autopilot's again.
	cs.send(t, chat, "Go with A, and keep going.")
	if got := prompt(); got != "Go with A, and keep going." {
		t.Fatalf("the user's message reached the agent as %q", got)
	}
	if got, _ := cs.st.GetQuestion(ctx, second.ID); got.Status != store.QuestionAnswered || got.Answer.By.Actor != store.ActorUser || got.Delegation != nil {
		t.Fatalf("the second question after the user's message: status %s answer %+v delegation %+v", got.Status, got.Answer, got.Delegation)
	}
	third := turn("t3")
	if third.Status != store.QuestionAnswered || third.Answer.By.Source != "autopilot" || prompt() != "Go with: Option A: fast" {
		t.Fatalf("the third question: status %s answer %+v delegation %+v", third.Status, third.Answer, third.Delegation)
	}
}
