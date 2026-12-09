package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

func TestHonestWaitingAskUserTimeoutReconnectWakeAndDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-honest", "honest-box", protocol.AgentAccount{
		ID: "agy-1", Agent: "agy", Label: "Agy", ChatSupported: true,
		Auth: protocol.AgentAuthStatus{State: protocol.AuthOK},
	})
	chat := cs.createChat(t, map[string]any{
		"title":      "honest waiting test",
		"worker_id":  "worker-honest",
		"agent":      "agy",
		"account_id": "agy-1",
	})

	// 1. Start a turn: engine turn is active and status is working.
	cs.send(t, chat, "deploy the service")
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	p1Env := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	p1, err := protocol.DecodePayload[protocol.AgentChatPrompt](p1Env)
	if err != nil || p1.TurnID == "" {
		t.Fatalf("decode prompt 1: %+v err=%v", p1, err)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusWorking || cs.h.chatTurnIdle(s) {
		t.Fatalf("during turn 1: status=%q turnIdle=%v; want working, false", s.Status, cs.h.chatTurnIdle(s))
	}

	// 2. ask_user hits the MCP call limit and returns "still open — STOP your turn".
	cs.h.AskUserTimeout = 25 * time.Millisecond
	text, qid, err := cs.h.questions.AskUserWait(ctx, chat.ID, question.AskUserInput{
		Question: "Deploy to production?",
		Context:  "Release v1.2 is built and verified.",
		WhyNow:   "Deployment waits on confirmation.",
		Options: []question.AskOption{
			{Label: "Yes", Consequence: "Deploys now", Recommended: true},
			{Label: "No", Consequence: "Holds deploy"},
		},
		Rationale: "All checks passed.",
	})
	if err != nil || qid != "" || !strings.Contains(text, "STOP your turn immediately") {
		t.Fatalf("askUserWait timeout: qid=%q err=%v text=%q", qid, err, text)
	}
	qs, _ := cs.st.ListQuestions(ctx, store.QuestionFilter{ChatID: chat.ID, Statuses: []store.QuestionStatus{store.QuestionOpen}})
	if len(qs) != 1 || !qs[0].Abandoned {
		t.Fatalf("expected 1 open abandoned question, got %+v", qs)
	}
	q := qs[0]

	// 3. Agent stops its turn (EventTurnEnd), worker reports ActivityDone and idle close.
	// Session MUST stay awaiting_decision and ActivityAsking while engine turn becomes idle.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 1, TurnID: p1.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 5*time.Second, "turn 1 ends", func() bool {
		return cs.h.chatTurnIdle(mustSession(t, cs.st, chat.ID))
	})
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{
		ChatID: chat.ID, State: protocol.ActivityDone, Label: "Done",
	})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 2, Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle,
	})
	// Wait until the idle status event is persisted so we know it was processed.
	waitFor(t, 5*time.Second, "idle event persisted", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, chat.ID, 0, 50)
		for _, e := range evs {
			if e.Kind == protocol.EventStatus {
				return true
			}
		}
		return false
	})

	s := mustSession(t, cs.st, chat.ID)
	if s.Status != protocol.ChatStatusAwaitingDecision {
		t.Fatalf("after EventTurnEnd + EventStatus(idle) with open question: status=%q, want %q", s.Status, protocol.ChatStatusAwaitingDecision)
	}
	if !cs.h.chatTurnIdle(s) {
		t.Fatalf("expected parked waiting session to be turn-idle")
	}
	if act, ok := cs.h.sessionActivity("chat:" + chat.ID); !ok || act.State != protocol.ActivityAsking {
		t.Fatalf("activity while parked = (%+v, %v), want ActivityAsking", act, ok)
	}

	// 4. Worker reconnects with no active tasks: failInterruptedChats MUST spare the parked session.
	cs.h.failInterruptedChats(ctx, &workerConn{id: "worker-honest", activeTasks: map[string]bool{}})
	s = mustSession(t, cs.st, chat.ID)
	if s.Status != protocol.ChatStatusAwaitingDecision || s.LastErrorJSON != "" {
		t.Fatalf("after worker reconnect: status=%q err=%q; want awaiting_decision with no error", s.Status, s.LastErrorJSON)
	}
	if gotQ, _ := cs.st.GetQuestion(ctx, q.ID); gotQ.Status != store.QuestionOpen {
		t.Fatalf("question status after reconnect = %q, want open", gotQ.Status)
	}

	// 5. User answers: parked session wakes immediately with a [Syre] answer note as a new turn.
	cs.postQuestion(t, q, "answer", map[string]any{"option_id": "option_1"})
	_ = w.expect(protocol.MsgAgentChatOpen, 5*time.Second)
	p2Env := w.expect(protocol.MsgAgentChatPrompt, 5*time.Second)
	p2, err := protocol.DecodePayload[protocol.AgentChatPrompt](p2Env)
	if err != nil {
		t.Fatalf("decode prompt 2: %v", err)
	}
	if !strings.Contains(p2.Text, "[Syre] Answer to your earlier question "+q.SID) || !strings.Contains(p2.Text, `The user chose: "Yes"`) {
		t.Fatalf("wake prompt = %q, want [Syre] answer note", p2.Text)
	}
	s = mustSession(t, cs.st, chat.ID)
	if s.Status != protocol.ChatStatusWorking || cs.h.chatTurnIdle(s) {
		t.Fatalf("after wake-up: status=%q turnIdle=%v; want working, false", s.Status, cs.h.chatTurnIdle(s))
	}

	// 6. Agent completes turn 2 normally with no open questions: transitions to done.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat.ID, Seq: 3, TurnID: p2.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 5*time.Second, "session transitions to done", func() bool {
		return mustSession(t, cs.st, chat.ID).Status == protocol.ChatStatusDone
	})
	w.send(protocol.MsgSessionActivity, protocol.SessionActivity{
		ChatID: chat.ID, State: protocol.ActivityDone, Label: "Done",
	})
	waitFor(t, 5*time.Second, "activity transitions to done", func() bool {
		act, ok := cs.h.sessionActivity("chat:" + chat.ID)
		return ok && act.State == protocol.ActivityDone
	})
}

func TestHonestWaitingPermissionAndProseQuestions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-honest-2", "honest-box-2", claudeAccount("claude", true))

	// A. Open permission question preserves awaiting_decision across EventStatus(idle) and normal
	// EventTurnEnd, while cancelled EventTurnEnd still transitions to cancelled.
	chatPerm := cs.createChat(t, map[string]any{"title": "perm wait", "worker_id": "worker-honest-2", "agent": "claude", "account_id": "claude"})
	cs.send(t, chatPerm, "run deploy script")
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	pPermEnv := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	pPerm, _ := protocol.DecodePayload[protocol.AgentChatPrompt](pPermEnv)

	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatPerm.ID, Seq: 1, TurnID: pPerm.TurnID, Kind: protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{
			ID: "el-perm-1", Kind: protocol.ElicitPermission, Title: "Run deploy.sh?",
			Options: []protocol.AgentElicitationOption{{ID: "allow_once", Label: "Allow once", Kind: "allow_once"}},
		},
	})
	cs.waitQuestion(t, chatPerm.ID, "open permission question", func(q store.Question) bool {
		return q.Kind == store.QuestionKindPermission && q.Pending()
	})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatPerm.ID, Seq: 2, Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle,
	})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatPerm.ID, Seq: 3, TurnID: pPerm.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 5*time.Second, "perm turn_end processed", func() bool {
		return cs.h.chatTurnIdle(mustSession(t, cs.st, chatPerm.ID))
	})
	if s := mustSession(t, cs.st, chatPerm.ID); s.Status != protocol.ChatStatusAwaitingDecision {
		t.Fatalf("permission chat after idle+turn_end: status=%q, want awaiting_decision", s.Status)
	}
	if act, ok := cs.h.sessionActivity("chat:" + chatPerm.ID); !ok || act.State != protocol.ActivityAsking {
		t.Fatalf("permission chat activity = (%+v, %v), want ActivityAsking", act, ok)
	}
	// Cancelled turn still transitions out of awaiting_decision to cancelled.
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatPerm.ID, Seq: 4, TurnID: pPerm.TurnID, Kind: protocol.EventTurnEnd, StopReason: "cancelled",
	})
	waitFor(t, 5*time.Second, "perm chat cancelled", func() bool {
		return mustSession(t, cs.st, chatPerm.ID).Status == protocol.ChatStatusCancelled
	})

	// B. Prose question created on EventTurnEnd transitions session to awaiting_decision + ActivityAsking,
	// survives EventStatus(idle) and worker reconnect, and settles to done when dismissed.
	chatProse := cs.createChat(t, map[string]any{"title": "prose wait", "worker_id": "worker-honest-2", "agent": "claude", "account_id": "claude"})
	cs.send(t, chatProse, "prepare release")
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	pProseEnv := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	pProse, _ := protocol.DecodePayload[protocol.AgentChatPrompt](pProseEnv)

	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatProse.ID, Seq: 10, TurnID: pProse.TurnID, Kind: protocol.EventMessage,
		Text: "The release branch is ready. Should I push the tag now?",
	})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatProse.ID, Seq: 11, TurnID: pProse.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	qProse := cs.waitQuestion(t, chatProse.ID, "open prose question", func(q store.Question) bool {
		return q.Source == store.QuestionSourceProse && q.Pending()
	})
	waitFor(t, 5*time.Second, "prose chat awaiting_decision", func() bool {
		return mustSession(t, cs.st, chatProse.ID).Status == protocol.ChatStatusAwaitingDecision
	})
	// The asking activity is set just after the status is stored.
	waitFor(t, 5*time.Second, "prose chat activity asking", func() bool {
		act, ok := cs.h.sessionActivity("chat:" + chatProse.ID)
		return ok && act.State == protocol.ActivityAsking
	})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chatProse.ID, Seq: 12, Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle,
	})
	// The idle event must be applied before the dismiss: arriving after it, it would
	// rightly turn the settled (done) chat idle.
	waitFor(t, 5*time.Second, "prose idle event persisted", func() bool {
		evs, _ := cs.st.ListChatEvents(ctx, chatProse.ID, 0, 50)
		for _, e := range evs {
			if e.Kind == protocol.EventStatus && strings.Contains(e.JSON, `"status":"idle"`) {
				return true
			}
		}
		return false
	})
	// The event is stored under the chat's lock, before the session row: taking the
	// lock waits until the hub has applied it.
	rt := cs.h.chatRT(chatProse.ID)
	rt.mu.Lock()
	//nolint:staticcheck // SA2001: the lock is taken only as a barrier: acquiring it waits for the hub
	rt.mu.Unlock()
	cs.h.failInterruptedChats(ctx, &workerConn{id: "worker-honest-2", activeTasks: map[string]bool{}})
	if s := mustSession(t, cs.st, chatProse.ID); s.Status != protocol.ChatStatusAwaitingDecision || s.LastErrorJSON != "" {
		t.Fatalf("prose chat after idle+reconnect: status=%q err=%q; want awaiting_decision", s.Status, s.LastErrorJSON)
	}
	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+qProse.ID+"/dismiss", nil)
	if code != http.StatusOK {
		t.Fatalf("dismiss prose question: %d %s", code, raw)
	}
	if s := mustSession(t, cs.st, chatProse.ID); s.Status != protocol.ChatStatusDone {
		t.Fatalf("prose chat after dismiss: status=%q, want done", s.Status)
	}
	if act, ok := cs.h.sessionActivity("chat:" + chatProse.ID); !ok || act.State != protocol.ActivityDone {
		t.Fatalf("prose chat activity after dismiss = (%+v, %v), want ActivityDone", act, ok)
	}
}

func TestHonestWaitingAnswerBeforeTurnEndAndDismissAbandoned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "worker-honest-3", "honest-box-3", claudeAccount("claude", true))

	// A. Answer arrives after ask_user timeout while the agent is still finishing its turn:
	// held until EventTurnEnd, then delivered automatically via onChatIdle.
	chat1 := cs.createChat(t, map[string]any{"title": "race window", "worker_id": "worker-honest-3", "agent": "claude", "account_id": "claude"})
	cs.send(t, chat1, "start")
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	p1Env := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	p1, _ := protocol.DecodePayload[protocol.AgentChatPrompt](p1Env)

	cs.h.AskUserTimeout = 20 * time.Millisecond
	_, _, err := cs.h.questions.AskUserWait(ctx, chat1.ID, question.AskUserInput{
		Question: "Keep strict mode?",
		Context:  "Configuring linter.",
		WhyNow:   "Need choice before writing config.",
		Options: []question.AskOption{
			{Label: "Yes", Consequence: "Strict checks", Recommended: true},
			{Label: "No", Consequence: "Relaxed checks"},
		},
		Rationale: "Catches bugs early.",
	})
	if err != nil {
		t.Fatalf("askUserWait: %v", err)
	}
	q1 := cs.waitQuestion(t, chat1.ID, "abandoned q1", func(q store.Question) bool { return q.Pending() && q.Abandoned })
	// Turn 1 is still active: answering now must not send a prompt yet, and once EventTurnEnd
	// arrives, onChatIdle wakes the session with the [Syre] answer note.
	cs.postQuestion(t, q1, "answer", map[string]any{"option_id": "option_2"})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat1.ID, Seq: 1, TurnID: p1.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	_ = w.expect(protocol.MsgAgentChatOpen, 5*time.Second)
	p2Env := w.expect(protocol.MsgAgentChatPrompt, 5*time.Second)
	p2, _ := protocol.DecodePayload[protocol.AgentChatPrompt](p2Env)
	if !strings.Contains(p2.Text, "[Syre] Answer to your earlier question "+q1.SID) || !strings.Contains(p2.Text, `The user chose: "No"`) {
		t.Fatalf("deferred wake prompt = %q", p2.Text)
	}

	// B. Dismissing an abandoned ask_user question on a parked session settles it cleanly to done.
	chat2 := cs.createChat(t, map[string]any{"title": "dismiss abandoned", "worker_id": "worker-honest-3", "agent": "claude", "account_id": "claude"})
	cs.send(t, chat2, "start 2")
	_ = w.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	p3Env := w.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	p3, _ := protocol.DecodePayload[protocol.AgentChatPrompt](p3Env)

	_, _, err = cs.h.questions.AskUserWait(ctx, chat2.ID, question.AskUserInput{
		Question: "Archive old logs?",
		Context:  "Disk cleanup.",
		WhyNow:   "Waiting for confirmation.",
		Options: []question.AskOption{
			{Label: "Yes", Consequence: "Archives logs", Recommended: true},
			{Label: "No", Consequence: "Keeps logs"},
		},
		Rationale: "Frees space.",
	})
	if err != nil {
		t.Fatalf("askUserWait chat2: %v", err)
	}
	q2 := cs.waitQuestion(t, chat2.ID, "abandoned q2", func(q store.Question) bool { return q.Pending() && q.Abandoned })
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: chat2.ID, Seq: 1, TurnID: p3.TurnID, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
	})
	waitFor(t, 5*time.Second, "chat2 parked turn-idle", func() bool {
		s := mustSession(t, cs.st, chat2.ID)
		return cs.h.chatTurnIdle(s) && s.Status == protocol.ChatStatusAwaitingDecision
	})

	code, raw := cs.api(t, http.MethodPost, "/api/questions/"+q2.ID+"/dismiss", nil)
	if code != http.StatusOK {
		t.Fatalf("dismiss abandoned ask_user: %d %s", code, raw)
	}
	if s := mustSession(t, cs.st, chat2.ID); s.Status != protocol.ChatStatusDone {
		t.Fatalf("chat2 after dismissing abandoned question: status=%q, want done", s.Status)
	}
	if act, ok := cs.h.sessionActivity("chat:" + chat2.ID); !ok || act.State != protocol.ActivityDone {
		t.Fatalf("chat2 activity after dismiss = (%+v, %v), want ActivityDone", act, ok)
	}
}
