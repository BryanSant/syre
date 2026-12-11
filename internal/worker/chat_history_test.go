package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// syred asks the hub for a chat's history and gets the answer to its own request: the
// text, the hub's refusal as an error, and an error when the hub does not answer in time.
func TestDaemonFetchesAChatsHistoryFromTheHub(t *testing.T) {
	hub := newFakeHub(t)
	d, cancel := startTestDaemon(t, hub, nil)
	defer cancel()
	conn := hub.accept(t)
	// The hub accepted the link before syred finished setting it up on its side.
	linked := func() bool {
		d.sendMu.RLock()
		defer d.sendMu.RUnlock()
		return d.queues != nil
	}
	for deadline := time.Now().Add(10 * time.Second); !linked(); {
		if time.Now().After(deadline) {
			t.Fatal("syred never linked")
		}
		time.Sleep(10 * time.Millisecond)
	}

	type result struct {
		text string
		err  error
	}
	fetch := func(ctx context.Context, chatID, turnID string) (chan result, protocol.AgentChatHistoryRequest) {
		t.Helper()
		got := make(chan result, 1)
		go func() {
			text, err := d.fetchChatHistory(ctx, chatID, turnID)
			got <- result{text, err}
		}()
		req, err := protocol.DecodePayload[protocol.AgentChatHistoryRequest](conn.waitFor(t, 10*time.Second, "the history request",
			isType(protocol.MsgAgentChatHistoryRequest)))
		if err != nil || req.ChatID != chatID || req.TurnID != turnID || req.RequestID == "" {
			t.Fatalf("request %+v, err %v", req, err)
		}
		return got, req
	}
	ctx := context.Background()

	got, req := fetch(ctx, "chat-1", "t1")
	// An answer to another request is not this one's.
	conn.send(t, protocol.MsgAgentChatHistoryResult, "", protocol.AgentChatHistoryResult{RequestID: "someone-else", ChatID: "chat-1", Text: "wrong"})
	conn.send(t, protocol.MsgAgentChatHistoryResult, "", protocol.AgentChatHistoryResult{RequestID: req.RequestID, ChatID: "chat-1", Text: "the history", Turns: 2})
	if r := <-got; r.err != nil || r.text != "the history" {
		t.Fatalf("history %q, err %v", r.text, r.err)
	}

	got, req = fetch(ctx, "chat-2", "")
	conn.send(t, protocol.MsgAgentChatHistoryResult, "", protocol.AgentChatHistoryResult{RequestID: req.RequestID, ChatID: "chat-2", Error: "no chat chat-2 on this machine"})
	if r := <-got; r.err == nil || !strings.Contains(r.err.Error(), "no chat chat-2") || r.text != "" {
		t.Fatalf("history %q, err %v", r.text, r.err)
	}

	short, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	got, _ = fetch(short, "chat-3", "t3")
	if r := <-got; r.err == nil || r.text != "" {
		t.Fatalf("history %q, err %v", r.text, r.err)
	}
	d.chatHistory.mu.Lock()
	left := len(d.chatHistory.waiting)
	d.chatHistory.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d requests still waiting", left)
	}
}
