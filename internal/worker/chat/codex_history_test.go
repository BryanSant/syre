package chat

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

const codexTurnDone = `{"method":"turn/completed","params":{"threadId":"thr_1","turn":{"id":"turn_1","items":[],"status":"completed","error":null}}}`

// codexInputs are the texts codex was sent with method (turn/start, turn/steer), in order.
func codexInputs(f *fakeCodex, method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c["method"] != method {
			continue
		}
		params, _ := c["params"].(map[string]any)
		input, _ := params["input"].([]any)
		first, _ := input[0].(map[string]any)
		text, _ := first["text"].(string)
		out = append(out, text)
	}
	return out
}

// codexSay runs one turn to its end.
func codexSay(t *testing.T, s Session, rec *ccRecorder, turnID, text string) {
	t.Helper()
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: turnID, Text: text}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd && ev.TurnID == turnID })
}

// openLostCodex opens a chat whose thread codex no longer has.
func openLostCodex(t *testing.T, h *fakeHistory) (Session, *ccRecorder, *fakeCodex) {
	t.Helper()
	e, f, _ := newTestCodex(t, true)
	f.resumeError = map[string]any{"code": -32600, "message": "no rollout found for thread id thr_gone"}
	f.onTurn = func(p *ccFakeProc, _ int) { p.send(codexTurnDone) }
	s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w", AgentSessionID: "thr_gone", EngineHistory: h.fetch})
	return s, rec, f
}

// A thread codex cannot resume is replaced by a new one, with a note, and the chat's
// history goes with the first prompt sent to it, and only that one.
func TestCodexFailedResumeReplaysTheChatOnTheFirstPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	e, f, _ := newTestCodex(t, true)
	f.resumeError = map[string]any{"code": -32600, "message": "no rollout found for thread id thr_gone"}
	f.onTurn = func(p *ccFakeProc, _ int) { p.send(codexTurnDone) }
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), Account{ID: "codex", Label: "Codex"},
		protocol.AgentChatOpen{Cwd: "/w", AgentSessionID: "thr_gone", EngineHistory: h.fetch}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	note, _ := rec.wait(t, func(ev protocol.AgentChatEvent) bool { return strings.Contains(ev.Text, "Could not resume") })
	if note.Kind != protocol.EventStatus || !strings.HasPrefix(note.Text, "Could not resume the previous Codex session (codex thread/resume failed: no rollout found") ||
		!strings.HasSuffix(note.Text, "); starting a new one.") {
		t.Fatalf("note %+v", note)
	}
	if ready, _ := rec.wait(t, isKind(protocol.EventSessionReady)); ready.AgentSessionID != "thr_1" {
		t.Fatalf("ready = %+v", ready)
	}
	if start := f.lastCall("thread/start"); start == nil || start["params"].(map[string]any)["threadId"] != nil || h.asked() != "" {
		t.Fatalf("thread/start = %v, history asked for %q", start, h.asked())
	}
	codexSay(t, s, rec, "t1", "hi")
	codexSay(t, s, rec, "t2", "again")
	if got := codexInputs(f, "turn/start"); len(got) != 2 || got[0] != fakeHistoryText+"\n\nhi" || got[1] != "again" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A fetch that fails does not hold the turn, and the next prompt asks again. A steer into
// the running turn neither carries the history nor counts as the prompt that did.
func TestCodexFailedHistoryFetchRetriesAndASteerNeverCarriesIt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText, errs: []error{errors.New("the hub did not answer in time")}}
	s, rec, f := openLostCodex(t, h)
	hold := make(chan struct{})
	f.onTurn = func(p *ccFakeProc, n int) {
		if n == 1 {
			p.send(`{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"turn_1","itemId":"m","delta":"one"}}`)
			<-hold
		}
		p.send(codexTurnDone)
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	note, _ := rec.wait(t, func(ev protocol.AgentChatEvent) bool {
		return strings.Contains(ev.Text, "Could not fetch this chat's history")
	})
	if note.TurnID != "t1" || !strings.Contains(note.Text, "new Codex session (the hub did not answer in time)") {
		t.Fatalf("note %+v", note)
	}
	rec.wait(t, isKind(protocol.EventMessageDelta))
	if err := s.(Steerer).Steer(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "[Syre] note", Steer: true, SteerID: "steer-1"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, isKind(protocol.EventSteerHeard))
	close(hold)
	rec.wait(t, func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd && ev.TurnID == "t1" })
	if got := codexInputs(f, "turn/steer"); len(got) != 1 || got[0] != "[Syre] note" || h.asked() != "t1" {
		t.Fatalf("steers %q, history asked for %q", got, h.asked())
	}
	codexSay(t, s, rec, "t2", "again")
	codexSay(t, s, rec, "t3", "more")
	if got := codexInputs(f, "turn/start"); len(got) != 3 || got[0] != "hi" || got[1] != fakeHistoryText+"\n\nagain" || got[2] != "more" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1,t2" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A steer into the turn whose prompt carried the history is a plain steer.
func TestCodexSteerAfterAReplayIsPlain(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	s, rec, f := openLostCodex(t, h)
	hold := make(chan struct{})
	f.onTurn = func(p *ccFakeProc, _ int) {
		p.send(`{"method":"item/agentMessage/delta","params":{"threadId":"thr_1","turnId":"turn_1","itemId":"m","delta":"one"}}`)
		<-hold
		p.send(codexTurnDone)
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, isKind(protocol.EventMessageDelta))
	if err := s.(Steerer).Steer(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "[Syre] note", Steer: true, SteerID: "steer-1"}); err != nil {
		t.Fatal(err)
	}
	close(hold)
	rec.wait(t, isKind(protocol.EventTurnEnd))
	if got := codexInputs(f, "turn/steer"); len(got) != 1 || got[0] != "[Syre] note" || h.asked() != "t1" {
		t.Fatalf("steers %q, history asked for %q", got, h.asked())
	}
}

// A thread that resumed has the conversation, as has a new chat's first: no history is
// asked for.
func TestCodexResumedThreadAsksForNoHistory(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	for _, sid := range []string{"thr_1", ""} {
		e, f, _ := newTestCodex(t, true)
		f.onTurn = func(p *ccFakeProc, _ int) { p.send(codexTurnDone) }
		s, rec := openCodex(t, e, protocol.AgentChatOpen{Cwd: "/w", AgentSessionID: sid, EngineHistory: h.fetch})
		codexSay(t, s, rec, "t1", "hi")
		if got := codexInputs(f, "turn/start"); len(got) != 1 || got[0] != "hi" || h.asked() != "" {
			t.Fatalf("session %q: prompts %q, history asked for %q", sid, got, h.asked())
		}
	}
}

// A resume refused for sign-in still fails the open, as does a side conversation's fork
// whose own thread is gone (its chat is forked again): no new thread, no replay.
func TestCodexResumeAuthFailureAndForkStillFailTheOpen(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	cases := []struct {
		name string
		err  map[string]any
		open protocol.AgentChatOpen
		kind protocol.ErrorKind
	}{
		{"auth", map[string]any{"code": -32600, "message": "unexpected status 401 Unauthorized: Missing bearer or basic authentication in header"},
			protocol.AgentChatOpen{Cwd: "/w", AgentSessionID: "thr_gone"}, protocol.ErrKindAuth},
		{"fork", map[string]any{"code": -32600, "message": "no rollout found for thread id fork_saved"},
			protocol.AgentChatOpen{Cwd: "/w", AgentSessionID: "fork_saved", ForkFrom: "thr_parent"}, protocol.ErrKindProtocol},
	}
	for _, tc := range cases {
		e, f, _ := newTestCodex(t, true)
		f.resumeError = tc.err
		rec := newCCRecorder()
		tc.open.EngineHistory = h.fetch
		s, err := e.Open(context.Background(), Account{ID: "codex", Label: "Codex"}, tc.open, rec.emit)
		if err == nil {
			_ = s.Close()
			t.Fatalf("%s: the open succeeded", tc.name)
		}
		if ev, _ := rec.wait(t, isKind(protocol.EventError)); ev.Error.Kind != tc.kind {
			t.Fatalf("%s: error %+v", tc.name, ev.Error)
		}
		if f.lastCall("thread/start") != nil || f.lastCall("thread/fork") != nil || h.asked() != "" {
			t.Fatalf("%s: a new thread was started, or history asked for (%q)", tc.name, h.asked())
		}
	}
}
