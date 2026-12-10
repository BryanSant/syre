package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// TestAgentChatWithRealSyredMockEngine drives a real syred (with
// --enable-mock-driver) through the hub using only the agent chat protocol. It
// skips until syred reports a chat-capable "mock" account (the worker's mock
// chat engine). The mock engine reacts to prompt directives: ASK_PERMISSION, ASK_QUESTION,
// FAIL_AUTH, HIT_LIMIT, CRASH_AGENT, SLOW_TURN.
func TestAgentChatWithRealSyredMockEngine(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wCfg := config.DefaultWorkerConfig()
	wCfg.ControllerURL = cs.wsURL("/ws/worker")
	wCfg.WorkerID = "worker-chat-e2e"
	wCfg.Name = "chat-e2e"
	wCfg.HostGroup = "chat-e2e"
	wCfg.EnableMockDriver = true
	daemon := newTestDaemon(t, wCfg, drivers.DefaultRegistry, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = daemon.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var mockAcct *AgentAccountView
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && mockAcct == nil {
		views, _ := cs.h.agentAccountViews(ctx)
		for i := range views {
			if views[i].Agent == "mock" && views[i].ChatSupported {
				mockAcct = &views[i]
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if mockAcct == nil {
		t.Skip("syred did not report a chat-capable mock account (mock chat engine not available in this build)")
	}

	b := cs.dialBrowser(t)
	chat := cs.createChat(t, map[string]any{"worker_id": "worker-chat-e2e", "agent": "mock", "account_id": mockAcct.ID})

	// waitTurn collects events until the turn ends (turn_end or error) and returns them.
	waitTurn := func(onEvent func(protocol.AgentChatEvent)) []protocol.AgentChatEvent {
		t.Helper()
		var evs []protocol.AgentChatEvent
		until := time.Now().Add(20 * time.Second)
		for time.Now().Before(until) {
			env := b.expect(protocol.MsgAgentChatEvent, time.Until(until))
			ev, _ := protocol.DecodePayload[protocol.AgentChatEvent](env)
			if ev.ChatID != chat.ID {
				continue
			}
			evs = append(evs, ev)
			if onEvent != nil {
				onEvent(ev)
			}
			if ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError {
				return evs
			}
		}
		t.Fatalf("turn did not end; events: %+v", evs)
		return nil
	}
	send := func(text string) {
		b.send(protocol.MsgChatSend, hubchat.SendRequest{SessionID: chat.ID, Content: text})
	}
	last := func(evs []protocol.AgentChatEvent) protocol.AgentChatEvent { return evs[len(evs)-1] }

	send("hello")
	if ev := last(waitTurn(nil)); ev.Kind != protocol.EventTurnEnd {
		if ev.Error != nil {
			t.Fatalf("hello turn ended with error %+v (event %+v)", *ev.Error, ev)
		}
		t.Fatalf("hello turn ended with %+v", ev)
	}
	if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusDone {
		t.Fatalf("status after hello: %q", s.Status)
	}

	// Elicitations (permission from the engine, a question for ASK_QUESTION) are answered
	// with the first option, or free text.
	answer := func(ev protocol.AgentChatEvent) {
		if ev.Kind != protocol.EventElicitation || ev.Elicitation == nil {
			return
		}
		req := chatRespondRequest{SessionID: chat.ID, ElicitationID: ev.Elicitation.ID, Text: "yes"}
		if len(ev.Elicitation.Options) > 0 {
			req.OptionID = ev.Elicitation.Options[0].ID
		}
		b.send(msgChatRespond, req)
	}
	for _, kw := range []string{"ASK_PERMISSION", "ASK_QUESTION"} {
		send(kw)
		evs := waitTurn(answer)
		sawElicit := false
		for _, ev := range evs {
			sawElicit = sawElicit || ev.Kind == protocol.EventElicitation
		}
		if !sawElicit || last(evs).Kind != protocol.EventTurnEnd {
			t.Fatalf("%q turn: elicitation=%v last=%+v", kw, sawElicit, last(evs))
		}
	}

	// The usage limit is last: it moves the chat to the other account.
	for _, c := range []struct {
		kw   string
		kind protocol.ErrorKind
	}{{"FAIL_AUTH", protocol.ErrKindAuth}, {"CRASH_AGENT", protocol.ErrKindExit}, {"HIT_LIMIT", protocol.ErrKindUsageLimit}} {
		kw, kind := c.kw, c.kind
		send(kw)
		ev := last(waitTurn(nil))
		if ev.Kind != protocol.EventError || ev.Error == nil || ev.Error.Kind != kind {
			t.Fatalf("%q: want error %s, got %+v", kw, kind, ev)
		}
		if s := mustSession(t, cs.st, chat.ID); s.Status != protocol.ChatStatusFailed || !strings.Contains(s.LastErrorJSON, `"`+string(kind)+`"`) {
			t.Fatalf("%q: session %+v", kw, s)
		}
	}
	// A turn that hit the limit before the agent did anything is sent again by the hub on
	// the next account, where this prompt hits the limit too; with every account used up
	// the chat stays there.
	if ev := last(waitTurn(nil)); ev.Kind != protocol.EventError || ev.Error == nil || ev.Error.Kind != protocol.ErrKindUsageLimit {
		t.Fatalf("the turn sent again: %+v", ev)
	}
	if s := mustSession(t, cs.st, chat.ID); s.AccountID == "" || s.AccountID == chat.AccountID {
		t.Fatalf("the chat did not move off %q: %+v", chat.AccountID, s)
	}

	// SLOW_TURN can be cancelled.
	// Cancelled once the engine streams its first tick: the turn is under way.
	send("SLOW_TURN")
	cancelSent := false
	ev := last(waitTurn(func(ev protocol.AgentChatEvent) {
		if ev.Kind == protocol.EventMessageDelta && !cancelSent {
			cancelSent = true
			b.send(msgChatControl, chatControlRequest{SessionID: chat.ID, Cancel: true})
		}
	}))
	if ev.Kind == protocol.EventTurnEnd && ev.StopReason != "canceled" {
		t.Fatalf("slow turn after cancel: %+v", ev)
	}

	// The transcript is persisted and coalesced.
	code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chat.ID+"/events", nil)
	var tr struct {
		Events []store.ChatEvent `json:"events"`
	}
	_ = json.Unmarshal(raw, &tr)
	if code != 200 || len(tr.Events) == 0 {
		t.Fatalf("transcript: %d %s", code, raw)
	}
}
