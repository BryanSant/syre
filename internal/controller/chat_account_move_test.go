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

// A turn Syre started (a board pulse) that fails on a used-up account goes again on the
// next one as what it was: Syre's note with its pulse, starting the turn, and not a
// message from the person.
func TestPulseTurnOnAUsedUpAccountIsSentAgainAsANote(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 60 * time.Millisecond
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true), claudeAccount("claude2", false))

	chat := cs.createChat(t, map[string]any{"account_id": "claude", "fleet_tools": true})
	if err := cs.st.SetSettings(context.Background(), map[string]string{orchestratorChatSetting: chat.ID}); err != nil {
		t.Fatal(err)
	}
	code := 0
	w.send(protocol.MsgExecEvent, protocol.ExecEventPayload{
		ExecID: "x-b1-12345678", OriginChatID: chat.ID, Command: "make test",
		Status: protocol.ExecStatusCompleted, ExitCode: &code, DurationMS: 65_000,
	})
	prompt, _ := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 3*time.Second))
	if !strings.HasPrefix(prompt.Text, "[SYRE PULSE |") {
		t.Fatalf("the pulse turn's prompt:\n%s", prompt.Text)
	}
	w.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{ChatID: chat.ID, Seq: 1, TurnID: prompt.TurnID, Kind: protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: "weekly limit reached"}})

	again, err := protocol.DecodePayload[protocol.AgentChatPrompt](w.expect(protocol.MsgAgentChatPrompt, 5*time.Second))
	if err != nil || again.Text != prompt.Text || again.TurnID == prompt.TurnID {
		t.Fatalf("the pulse was not sent again: %+v %v", again, err)
	}
	if s := mustSession(t, cs.st, chat.ID); s.AccountID != "claude2" {
		t.Fatalf("the chat did not move: %+v", s)
	}
	for _, turn := range []string{prompt.TurnID, again.TurnID} {
		if user, notes := turnStarters(t, cs.st, chat.ID, turn); user != 0 || len(notes) != 1 || !notes[0].StartsTurn || notes[0].Pulse == nil {
			t.Fatalf("turn %s: %d user message(s), notes %+v; want Syre's pulse note alone, starting the turn", turn, user, notes)
		}
	}
	evs, err := cs.st.ListChatEvents(context.Background(), chat.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	said := false
	for _, ce := range evs {
		said = said || ce.Kind == protocol.EventNotice && strings.Contains(ce.JSON, "sent its note again")
	}
	if !said {
		t.Fatal("the chat did not say Syre sent its note again")
	}
}
