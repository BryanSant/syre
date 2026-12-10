package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
)

// A chat whose turn fails on a used-up account moves by itself: the account cools down
// until its window resets, the chat goes to the next account in the person's order, the
// chat says so, and the person's message is sent again there.
func TestChatMovesOffAUsedUpAccountByItself(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), claudeAccount("claude2", false))
	b := cs.dialBrowser(t)

	chat := cs.createChat(t, map[string]any{"account_id": "claude"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "fix the build"})
	if open := decodeOpen(t, w); open.AccountID != "claude" {
		t.Fatalf("first open: %+v", open)
	}
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	resets := time.Now().Add(2 * time.Hour).UTC()
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: "weekly limit reached", Window: "seven_day", ResetsAt: &resets}})

	again, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 5*time.Second))
	if err != nil || !strings.Contains(again.Text, "fix the build") || again.TurnID == prompt.TurnID {
		t.Fatalf("the message was not sent again: %+v %v", again, err)
	}
	if s := mustSession(t, cs.st, chat.ID); s.AccountID != "claude2" || s.Agent != "claude" {
		t.Fatalf("the chat did not move: %+v", s)
	}
	p, err := cs.st.GetSubscription(ctx, "claude")
	if err != nil || p.Status != protocol.SubscriptionStatusCoolingDown || p.CooldownUntil == nil || !p.CooldownUntil.Equal(resets) {
		t.Fatalf("the used-up subscription: %+v %v", p, err)
	}
	sawNotice := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !sawNotice {
		ev, err := protocol.DecodePayload[protocol.AgentChatEvent](b.expect(protocol.MsgAgentChatEvent, time.Until(deadline)))
		if err != nil {
			break
		}
		sawNotice = ev.Kind == protocol.EventNotice && strings.Contains(ev.Text, "moved this chat to Claude2")
	}
	if !sawNotice {
		t.Fatal("the chat did not say it moved")
	}
	// The account view names the same substitute a page would offer.
	views, err := cs.h.agentAccountViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if want := map[string]string{"claude": "claude2", "claude2": ""}[v.ID]; v.Substitute != want {
			t.Fatalf("substitute of %s = %q, want %q", v.ID, v.Substitute, want)
		}
	}
}

// A turn that already answered is not sent again (that would repeat its work): the
// account still cools down, and the error stays for the person.
func TestChatThatAnsweredIsNotSentAgain(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), claudeAccount("claude2", false))
	b := cs.dialBrowser(t)

	chat := cs.createChat(t, map[string]any{"account_id": "claude"})
	b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: "fix the build"})
	decodeOpen(t, w)
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventMessage, Text: "Looking at it."})
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, Seq: 2, TurnID: prompt.TurnID, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: "weekly limit reached"}})
	waitFor(t, 3*time.Second, "the subscription to cool down", func() bool {
		p, err := cs.st.GetSubscription(ctx, "claude")
		return err == nil && p.Status == protocol.SubscriptionStatusCoolingDown
	})
	if got := w.drain(protocol.MsgAgentChatPrompt, 500*time.Millisecond); len(got) != 0 {
		t.Fatal("a turn that had answered was sent again")
	}
	if s := mustSession(t, cs.st, chat.ID); s.AccountID != "claude" {
		t.Fatalf("the chat moved without a send: %+v", s)
	}
}
