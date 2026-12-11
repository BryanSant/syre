package controller

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// noticesOf are the chat's notice events.
func noticesOf(t *testing.T, st store.Store, chatID string) []protocol.AgentChatEvent {
	t.Helper()
	evs, err := st.ListChatEvents(context.Background(), chatID, 0, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var out []protocol.AgentChatEvent
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil && ev.Kind == protocol.EventNotice {
			out = append(out, ev)
		}
	}
	return out
}

// A machine whose agent session could not be resumed asks for the chat's conversation
// while it sends the turn's prompt: the hub answers with the raw-tail replay within the
// budget, without the turn being sent, and says so in the chat. A machine the chat is not
// on, or a chat that is not there, is refused.
func TestAgentChatHistoryRequest(t *testing.T) {
	t.Parallel()
	cs := newChatServerWith(t, filepath.Join(t.TempDir(), "hub.db"), func(cfg *config.ControllerConfig) { cfg.Snapshots.ReplayTokens = 60 })
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	other := cs.connectAgentWorker(t, "w2", "other", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "hello", "worker_id": "w1"})
	if chat.WorkerID != "w1" {
		t.Fatalf("chat on %s", chat.WorkerID)
	}
	b := cs.dialBrowser(t)
	seq := int64(0)
	say := func(text string) string {
		t.Helper()
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: text})
		decodeOpen(t, w)
		p, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return p.TurnID
	}
	answer := func(turn, text string) {
		t.Helper()
		for _, ev := range []protocol.AgentChatEvent{
			{Kind: protocol.EventMessage, Text: text, TurnID: turn},
			{Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn, TurnID: turn},
		} {
			seq++
			ev.Seq, ev.ChatID = seq, chat.ID
			w.send(protocol.MsgAgentChatEvent, ev)
		}
		waitFor(t, 5*time.Second, "the turn to end", func() bool { return mustSession(t, cs.st, chat.ID).Status == protocol.ChatStatusDone })
	}
	answer(say("first question "+strings.Repeat("x", 400)), "first answer")
	answer(say("second question"), "second answer")
	turn := say("third question")

	ask := func(fw *fakeWorker, chatID, turnID string) protocol.AgentChatHistoryResult {
		t.Helper()
		fw.send(protocol.MsgAgentChatHistoryRequest, protocol.AgentChatHistoryRequest{ChatID: chatID, RequestID: "r-" + chatID, TurnID: turnID})
		res, err := protocol.DecodePayload[protocol.AgentChatHistoryResult](fw.expect(protocol.MsgAgentChatHistoryResult, 3*time.Second))
		if err != nil || res.RequestID != "r-"+chatID || res.ChatID != chatID {
			t.Fatalf("result %+v, err %v", res, err)
		}
		return res
	}
	// Refused: another machine's chat, and no such chat. Nothing is recorded.
	for _, res := range []protocol.AgentChatHistoryResult{ask(other, chat.ID, turn), ask(w, "no-such-chat", turn)} {
		if res.Error == "" || res.Text != "" {
			t.Fatalf("a refused request got %+v", res)
		}
	}
	if n := noticesOf(t, cs.st, chat.ID); len(n) != 0 {
		t.Fatalf("notices after refusals: %+v", n)
	}

	res := ask(w, chat.ID, turn)
	if res.Error != "" || res.Turns != 1 || res.Omitted != 1 {
		t.Fatalf("result %+v", res)
	}
	for _, want := range []string{`<syre-session-history chat="` + chat.SID + `">`, "The claude session of this chat could not be resumed",
		"(Older turns 1..1 of 2", "[user] second question\n[assistant] second answer\n</syre-session-history>"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("history lacks %q:\n%s", want, res.Text)
		}
	}
	for _, not := range []string{"third question", "first question"} {
		if strings.Contains(res.Text, not) {
			t.Fatalf("history has %q:\n%s", not, res.Text)
		}
	}
	n := noticesOf(t, cs.st, chat.ID)
	if len(n) != 1 || n[0].Text != "New claude session, 1 turn replayed (1 older left out)." || n[0].TurnID != turn {
		t.Fatalf("notices %+v", n)
	}
	// The whole conversation when no turn is named (a prompt the hub did not number).
	if res := ask(w, chat.ID, ""); res.Turns != 2 || !strings.Contains(res.Text, "[user] third question") {
		t.Fatalf("result %+v", res)
	}
}

// A chat with no earlier conversation has nothing to replay: empty text, no error, no note.
func TestAgentChatHistoryRequestOfANewChat(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	chat := cs.createChat(t, map[string]any{"title": "hello"})
	b := cs.dialBrowser(t)
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "hi"})
	decodeOpen(t, w)
	p, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	w.send(protocol.MsgAgentChatHistoryRequest, protocol.AgentChatHistoryRequest{ChatID: chat.ID, RequestID: "r1", TurnID: p.TurnID})
	res, err := protocol.DecodePayload[protocol.AgentChatHistoryResult](w.expect(protocol.MsgAgentChatHistoryResult, 3*time.Second))
	if err != nil || res.Error != "" || res.Text != "" || res.Turns != 0 || res.RequestID != "r1" {
		t.Fatalf("result %+v, err %v", res, err)
	}
	if n := noticesOf(t, cs.st, chat.ID); len(n) != 0 {
		t.Fatalf("notices %+v", n)
	}
}
