package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store"
)

// snoozeFixture is a chat (working an issue) with a pending ask_user question, without a
// worker: the test drives the chat's events itself.
func snoozeFixture(t *testing.T) (*chatServer, store.ChatSession, store.Question) {
	t.Helper()
	cs := newChatServer(t)
	ctx := context.Background()
	tk, err := cs.st.CreateIssue(ctx, store.Issue{Title: "Snooze wake", ProjectID: store.DefaultProjectID, Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{Title: "Asker", Backend: store.ChatBackendAgent, Agent: "mock", IssueID: tk.ID}); err != nil {
		t.Fatal(err)
	}
	all, _ := cs.st.ListChatSessions(ctx, 10)
	var chat store.ChatSession
	for _, c := range all {
		if c.Title == "Asker" {
			chat = c
		}
	}
	if chat.ID == "" || chat.IssueID != tk.ID {
		t.Fatalf("chat: %+v", chat)
	}
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, TurnID: "t1"})
	q := cs.askSame(t, chat)
	return cs, chat, q
}

func (cs *chatServer) emit(t *testing.T, chatID string, ev protocol.AgentChatEvent) {
	t.Helper()
	if _, ok := cs.h.emitChatEvent(context.Background(), chatID, ev, hubchat.EmitOpts{}); !ok {
		t.Fatalf("emit %s failed", ev.Kind)
	}
}

func (cs *chatServer) askSame(t *testing.T, chat store.ChatSession) store.Question {
	t.Helper()
	return cs.ask(t, chat, "Ship the snooze wake today?")
}

func (cs *chatServer) ask(t *testing.T, chat store.ChatSession, prompt string) store.Question {
	t.Helper()
	q, reused, err := cs.h.questions.CreateOrReuse(context.Background(), chat, store.Question{
		ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceAskUser, Prompt: prompt,
		Options: []store.QuestionOption{{ID: "option_1", Label: "Yes"}, {ID: "option_2", Label: "No"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reused {
		cs.h.questions.AfterCreated(q)
	}
	return q
}

func (cs *chatServer) snooze(t *testing.T, q store.Question) {
	t.Helper()
	got, err := cs.h.questions.Snooze(context.Background(), q.ID, time.Hour)
	if err != nil || got.SnoozedUntil == nil {
		t.Fatalf("snooze: %+v %v", got.SnoozedUntil, err)
	}
}

func (cs *chatServer) snoozed(t *testing.T, id string) bool {
	t.Helper()
	q, err := cs.st.GetQuestion(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return question.IsSnoozed(q, time.Now())
}

// stillSnoozed asserts the question stays snoozed. Wakes run inline with the activity
// that causes them (onChatTransitionWake, afterQuestionCreated, issueCommented), so
// there is nothing to wait for.
func (cs *chatServer) stillSnoozed(t *testing.T, id, after string) {
	t.Helper()
	if !cs.snoozed(t, id) {
		t.Fatalf("woken by %s", after)
	}
}

func (cs *chatServer) waitWoken(t *testing.T, id, by string) {
	t.Helper()
	waitFor(t, 5*time.Second, "woken by "+by, func() bool { return !cs.snoozed(t, id) })
}

func questionPrompt(q store.Question) *protocol.AgentElicitation {
	return &protocol.AgentElicitation{ID: question.ElicitationID(q.ID), Kind: protocol.ElicitQuestion, Title: q.Prompt, QuestionID: q.ID}
}

func TestSnoozeNotWokenByInTurnStreaming(t *testing.T) {
	t.Parallel()
	cs, chat, q := snoozeFixture(t)
	// ask_user shows the question in the chat (awaiting_decision).
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventElicitation, Elicitation: questionPrompt(q)})
	cs.snooze(t, q)
	// The ask_user call gives up waiting; the agent streams on in the same turn, then ends it.
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, Elicitation: &protocol.AgentElicitation{ID: question.ElicitationID(q.ID)}})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "Still "})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: "thinking"})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "tc1", Name: "Read"}})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: "m1", Text: "Still working while you decide."})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventUsage})
	// Showing the snoozed question's own prompt again isn't new activity either.
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventElicitation, Elicitation: questionPrompt(q)})
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventElicitationOK, Elicitation: &protocol.AgentElicitation{ID: question.ElicitationID(q.ID)}})
	// The asking turn ending: the agent still waits on the same question.
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"})
	cs.stillSnoozed(t, q.ID, "in-turn streaming or the asking turn's end")
}

func TestSnoozeWokenByNewTurn(t *testing.T) {
	t.Parallel()
	cs, chat, q := snoozeFixture(t)
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"})
	cs.snooze(t, q)
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking, TurnID: "t2"})
	cs.waitWoken(t, q.ID, "a new turn")
}

func TestSnoozeWokenWhenSessionWaitsOnUser(t *testing.T) {
	t.Parallel()
	cs, chat, q := snoozeFixture(t)
	cs.snooze(t, q)
	// Another prompt (a permission request) puts the chat into awaiting_decision.
	cs.emit(t, chat.ID, protocol.AgentChatEvent{Kind: protocol.EventElicitation, Elicitation: &protocol.AgentElicitation{
		ID: "perm-1", Kind: protocol.ElicitPermission, Title: "Run rm -rf build?"}})
	cs.waitWoken(t, q.ID, "a status change into awaiting_decision")
}

func TestSnoozeWokenByReaskAndNewQuestion(t *testing.T) {
	t.Parallel()
	cs, chat, q := snoozeFixture(t)
	cs.snooze(t, q)
	again := cs.askSame(t, chat)
	if again.ID != q.ID || again.AskCount != 2 || again.SnoozedUntil != nil {
		t.Fatalf("re-ask: id=%s count=%d snoozed=%v", again.SID, again.AskCount, again.SnoozedUntil)
	}
	if cs.snoozed(t, q.ID) {
		t.Fatal("re-ask did not wake the question")
	}

	cs.snooze(t, q)
	other := cs.ask(t, chat, "Also bump the version?")
	cs.waitWoken(t, q.ID, "a new question from the session")
	if cs.snoozed(t, other.ID) {
		t.Fatal("new question snoozed")
	}
	// The woken question is back among the active ones (oldest first).
	views, err := cs.h.questions.Queue(context.Background(), false, "")
	if err != nil || len(views) != 2 || views[0].ID != q.ID {
		t.Fatalf("queue after wake: %d %v", len(views), err)
	}
}

func TestSnoozeWokenByIssueComment(t *testing.T) {
	t.Parallel()
	cs, chat, q := snoozeFixture(t)
	cs.snooze(t, q)
	code, raw := cs.api(t, http.MethodPost, "/api/issues/"+chat.IssueID+"/comments", map[string]any{"body": "Ship it after the review."})
	if code != http.StatusCreated {
		t.Fatalf("comment: %d %s", code, raw)
	}
	if cs.snoozed(t, q.ID) {
		t.Fatal("issue comment did not wake the question")
	}
}

// Live check with the mock engine: the agent's ask_user gives up waiting, the user
// snoozes the question, then sends the agent a new message: the question comes back.
func TestSnoozeWokenByMockSessionActivity(t *testing.T) {
	t.Parallel()
	cs, acct := mockFleet(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-q", "agent": "mock", "account_id": acct})
	cs.h.AskUserTimeout = 300 * time.Millisecond
	cs.send(t, chat, "ASK_USER")
	cs.waitReply(t, chat.ID, "Ask result: The question is still open")
	q := cs.waitQuestion(t, chat.ID, "abandoned question", func(q store.Question) bool { return q.Pending() && q.Abandoned })
	waitFor(t, 5*time.Second, "chat turn idle while parked in awaiting_decision", func() bool {
		s := mustSession(t, cs.st, chat.ID)
		return cs.h.chatTurnIdle(s) && s.Status == protocol.ChatStatusAwaitingDecision
	})
	cs.postQuestion(t, q, "snooze", map[string]any{"minutes": 60})
	cs.stillSnoozed(t, q.ID, "nothing")

	cs.send(t, chat, "hello there")
	cs.waitWoken(t, q.ID, "the user's next message (a new turn)")
}
