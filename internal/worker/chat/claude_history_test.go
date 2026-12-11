package chat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// claudePrompts are the texts of the user messages every launched claude was written, in
// order.
func claudePrompts(l *ccFakeLauncher) []string {
	l.mu.Lock()
	procs := append([]*ccFakeProc(nil), l.procs...)
	l.mu.Unlock()
	var out []string
	for _, p := range procs {
		for _, m := range p.writtenMsgs() {
			if m["type"] != "user" {
				continue
			}
			msg, _ := m["message"].(map[string]any)
			content, _ := msg["content"].([]any)
			first, _ := content[0].(map[string]any)
			text, _ := first["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// claudeTurns answers every prompt with the session's init and a successful result.
func claudeTurns() fakeClaudeOpts {
	return fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, _ int) {
		sid := argValue(p.spec.Args, "--session-id")
		if sid == "" {
			sid = argValue(p.spec.Args, "--resume")
		}
		p.send(`{"type":"system","subtype":"init","session_id":"` + sid + `","model":"m","permissionMode":"default"}`)
		p.send(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":1,"output_tokens":2}}`)
	}}
}

// claudeAccountIn is an account whose conversations are kept under a folder of the test.
func claudeAccountIn(t *testing.T) Account {
	t.Helper()
	return Account{ID: "claude", Label: "Claude", Env: map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()}}
}

// storeClaudeTranscript makes the account have conversation sid for cwd.
func storeClaudeTranscript(t *testing.T, acct Account, cwd, sid string) string {
	t.Helper()
	path := claudeTranscriptPath(acct, cwd, sid)
	if path == "" {
		t.Fatal("no transcript path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func claudeSay(t *testing.T, s Session, rec *ccRecorder, turnID, text string) {
	t.Helper()
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: turnID, Text: text}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd && ev.TurnID == turnID })
}

// A conversation the account does not have is replaced by a new one, with a note, and the
// chat's history goes with the first prompt sent to it, and only that one.
func TestClaudeMissingConversationReplaysTheChatOnTheFirstPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	e, l := newTestClaude(t, claudeTurns())
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), claudeAccountIn(t), protocol.AgentChatOpen{Cwd: t.TempDir(), AgentSessionID: "sess-gone", EngineHistory: h.fetch}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rec.wait(t, func(ev protocol.AgentChatEvent) bool { return strings.Contains(ev.Text, "starting a new conversation") })
	if ready, _ := rec.wait(t, isKind(protocol.EventSessionReady)); ready.AgentSessionID == "" || ready.AgentSessionID == "sess-gone" {
		t.Fatalf("ready = %+v", ready)
	}
	if slices.Contains(l.last().spec.Args, "--resume") || h.asked() != "" {
		t.Fatalf("argv %v, history asked for %q", l.last().spec.Args, h.asked())
	}
	claudeSay(t, s, rec, "t1", "hi")
	claudeSay(t, s, rec, "t2", "again")
	if got := claudePrompts(l); len(got) != 2 || got[0] != fakeHistoryText+"\n\nhi" || got[1] != "again" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A fetch that fails does not hold the turn: the prompt goes without the history, the
// chat says so, and the next prompt asks again.
func TestClaudeFailedHistoryFetchRetriesOnTheNextPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText, errs: []error{errors.New("the hub did not answer in time")}}
	e, l := newTestClaude(t, claudeTurns())
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), claudeAccountIn(t), protocol.AgentChatOpen{Cwd: t.TempDir(), AgentSessionID: "sess-gone", EngineHistory: h.fetch}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	note, _ := rec.wait(t, func(ev protocol.AgentChatEvent) bool {
		return strings.Contains(ev.Text, "Could not fetch this chat's history")
	})
	if note.TurnID != "t1" || !strings.Contains(note.Text, "new Claude session (the hub did not answer in time)") {
		t.Fatalf("note %+v", note)
	}
	rec.wait(t, isKind(protocol.EventTurnEnd))
	claudeSay(t, s, rec, "t2", "again")
	claudeSay(t, s, rec, "t3", "more")
	if got := claudePrompts(l); len(got) != 3 || got[0] != "hi" || got[1] != fakeHistoryText+"\n\nagain" || got[2] != "more" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1,t2" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A turn that fails does not make the conversation good: the next prompt replays again.
func TestClaudeFailedTurnKeepsTheReplayForTheNextPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	e, l := newTestClaude(t, fakeClaudeOpts{onUser: func(p *ccFakeProc, _ map[string]any, n int) {
		if n == 1 {
			p.send(`{"type":"result","subtype":"error_during_execution","is_error":true,"usage":{"input_tokens":1,"output_tokens":2}}`)
			return
		}
		p.send(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":1,"output_tokens":2}}`)
	}})
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), claudeAccountIn(t), protocol.AgentChatOpen{Cwd: t.TempDir(), AgentSessionID: "sess-gone", EngineHistory: h.fetch}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_ = s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "hi"})
	rec.wait(t, isKind(protocol.EventError))
	claudeSay(t, s, rec, "t2", "again")
	claudeSay(t, s, rec, "t3", "more")
	if got := claudePrompts(l); len(got) != 3 || got[0] != fakeHistoryText+"\n\nhi" || got[1] != fakeHistoryText+"\n\nagain" || got[2] != "more" {
		t.Fatalf("prompts %q", got)
	}
}

// A conversation the account has is resumed, and a new chat starts its own: no history
// is asked for.
func TestClaudeResumedConversationAsksForNoHistory(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	for _, sid := range []string{"sess-kept", ""} {
		e, l := newTestClaude(t, claudeTurns())
		acct, cwd := claudeAccountIn(t), t.TempDir()
		if sid != "" {
			storeClaudeTranscript(t, acct, cwd, sid)
		}
		rec := newCCRecorder()
		s, err := e.Open(context.Background(), acct, protocol.AgentChatOpen{Cwd: cwd, AgentSessionID: sid, EngineHistory: h.fetch}, rec.emit)
		if err != nil {
			t.Fatal(err)
		}
		claudeSay(t, s, rec, "t1", "hi")
		_ = s.Close()
		if got := claudePrompts(l); len(got) != 1 || got[0] != "hi" || h.asked() != "" || argValue(l.last().spec.Args, "--resume") != sid {
			t.Fatalf("session %q: prompts %q, history asked for %q, argv %v", sid, got, h.asked(), l.last().spec.Args)
		}
	}
}

// refusingResume makes a claude started with --resume exit at once with stderr, as the
// CLI does for a conversation it does not have; any other start runs handler.
func refusingResume(l *ccFakeLauncher, stderr string) {
	handler := l.handler
	l.handler = func(p *ccFakeProc, msg map[string]any) {
		if slices.Contains(p.spec.Args, "--resume") {
			p.exit(1, stderr)
			return
		}
		handler(p, msg)
	}
}

// A restart whose --resume claude refuses (the conversation went since the session last
// ran) starts a new conversation, with a note, and replays the chat with that prompt.
func TestClaudeRefusedResumeAtRestartReplaysWithThatPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	e, l := newTestClaude(t, claudeTurns())
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), claudeAccountIn(t), protocol.AgentChatOpen{Cwd: t.TempDir(), EngineHistory: h.fetch}, rec.emit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ready, _ := rec.wait(t, isKind(protocol.EventSessionReady))
	claudeSay(t, s, rec, "t1", "hi")
	// The process goes (an idle close), and claude no longer has the conversation.
	refusingResume(l, "No conversation found with session ID: "+ready.AgentSessionID)
	l.last().exit(0, "")
	cs := s.(*claudeSession)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		cs.mu.Lock()
		gone := cs.proc == nil
		cs.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the exited process is still the session's")
		}
	}
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t2", Text: "again"}); err != nil {
		t.Fatal(err)
	}
	note, _ := rec.wait(t, func(ev protocol.AgentChatEvent) bool {
		return strings.Contains(ev.Text, "Could not resume the previous Claude session")
	})
	if note.Kind != protocol.EventStatus || !strings.HasSuffix(note.Text, "; starting a new one.") {
		t.Fatalf("note %+v", note)
	}
	rec.wait(t, func(ev protocol.AgentChatEvent) bool { return ev.Kind == protocol.EventTurnEnd && ev.TurnID == "t2" })
	if l.count() != 3 || argValue(l.last().spec.Args, "--session-id") == "" || argValue(l.last().spec.Args, "--session-id") == ready.AgentSessionID {
		t.Fatalf("launches %d, last argv %v", l.count(), l.last().spec.Args)
	}
	if got := claudePrompts(l); len(got) != 2 || got[0] != "hi" || got[1] != fakeHistoryText+"\n\nagain" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t2" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
	if id := s.AgentSessionID(); id == "" || id == ready.AgentSessionID {
		t.Fatalf("agent session %q", id)
	}
}

// A resume that fails for sign-in still fails the open: no new conversation, no replay.
func TestClaudeResumeAuthFailureStillFailsTheOpen(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	e, l := newTestClaude(t, claudeTurns())
	refusingResume(l, "Invalid API key · Please run /login")
	acct, cwd := claudeAccountIn(t), t.TempDir()
	storeClaudeTranscript(t, acct, cwd, "sess-kept")
	rec := newCCRecorder()
	s, err := e.Open(context.Background(), acct, protocol.AgentChatOpen{Cwd: cwd, AgentSessionID: "sess-kept", EngineHistory: h.fetch}, rec.emit)
	if err == nil {
		_ = s.Close()
		t.Fatal("the open succeeded")
	}
	if ev, _ := rec.wait(t, isKind(protocol.EventError)); ev.Error.Kind != protocol.ErrKindAuth {
		t.Fatalf("error %+v", ev.Error)
	}
	if l.count() != 1 || h.asked() != "" {
		t.Fatalf("launches %d, history asked for %q", l.count(), h.asked())
	}
}
