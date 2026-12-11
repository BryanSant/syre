package chat

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// fakeHistory is a chat's history fetch (protocol.AgentChatOpen.EngineHistory): it
// records the turns asked for and answers with text, or with the errors queued first.
type fakeHistory struct {
	mu    sync.Mutex
	text  string
	errs  []error
	turns []string
}

func (h *fakeHistory) fetch(_ context.Context, turnID string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turns = append(h.turns, turnID)
	if len(h.errs) > 0 {
		err := h.errs[0]
		h.errs = h.errs[1:]
		return "", err
	}
	return h.text, nil
}

func (h *fakeHistory) asked() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.turns, ",")
}

const fakeHistoryText = "<syre-session-history chat=\"c1\">\n--- turn 1\n[user] earlier\n</syre-session-history>"

// promptTexts are the texts of the session/prompt calls the fake agent logged, in order.
func promptTexts(t *testing.T, logPath string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(readLog(t, logPath), "\n") {
		raw, ok := strings.CutPrefix(line, "session/prompt ")
		if !ok {
			continue
		}
		var p struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil || len(p.Prompt) == 0 {
			t.Fatalf("session/prompt line %q: %v", line, err)
		}
		out = append(out, p.Prompt[0].Text)
	}
	return out
}

// say runs one turn to its end.
func say(t *testing.T, s *acpSession, rec *evRecorder, turnID, text string) {
	t.Helper()
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: turnID, Text: text}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, "the end of turn "+turnID, func(ev protocol.AgentChatEvent) bool {
		return ev.Kind == protocol.EventTurnEnd && ev.TurnID == turnID
	})
}

// A session started anew because the chat's own could not be resumed gets the chat's
// history with its first prompt, and only that one.
func TestACPFailedResumeReplaysTheChatOnTheFirstPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	s, rec, logPath := openFake(t, fakeOpts{agent: "copilot", fixture: "copilot", scenario: "basic"},
		protocol.AgentChatOpen{AgentSessionID: "missing", EngineHistory: h.fetch})
	rec.wait(t, "fallback note", func(ev protocol.AgentChatEvent) bool { return strings.Contains(ev.Text, "Could not resume") })
	if h.asked() != "" {
		t.Fatalf("history asked for before a prompt: %s", h.asked())
	}
	say(t, s, rec, "t1", "hi")
	say(t, s, rec, "t2", "again")
	got := promptTexts(t, logPath)
	if len(got) != 2 || got[0] != fakeHistoryText+"\n\nhi" || got[1] != "again" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A fetch that fails does not hold the turn: the prompt goes without the history, the
// chat says so, and the next prompt asks again.
func TestACPFailedHistoryFetchRetriesOnTheNextPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText, errs: []error{errors.New("the hub did not answer in time")}}
	s, rec, logPath := openFake(t, fakeOpts{agent: "copilot", fixture: "copilot", scenario: "basic"},
		protocol.AgentChatOpen{AgentSessionID: "missing", EngineHistory: h.fetch})
	say(t, s, rec, "t1", "hi")
	note := rec.wait(t, "the fetch failure note", func(ev protocol.AgentChatEvent) bool {
		return strings.Contains(ev.Text, "Could not fetch this chat's history")
	})
	if note.Kind != protocol.EventStatus || note.TurnID != "t1" || !strings.Contains(note.Text, "the hub did not answer in time") {
		t.Fatalf("note %+v", note)
	}
	say(t, s, rec, "t2", "again")
	say(t, s, rec, "t3", "more")
	got := promptTexts(t, logPath)
	if len(got) != 3 || got[0] != "hi" || got[1] != fakeHistoryText+"\n\nagain" || got[2] != "more" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1,t2" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A chat with nothing to replay (the hub's empty answer) is settled by the prompt too.
func TestACPEmptyHistorySettlesTheNewSession(t *testing.T) {
	h := &fakeHistory{}
	s, rec, logPath := openFake(t, fakeOpts{agent: "copilot", fixture: "copilot", scenario: "basic"},
		protocol.AgentChatOpen{AgentSessionID: "missing", EngineHistory: h.fetch})
	say(t, s, rec, "t1", "hi")
	say(t, s, rec, "t2", "again")
	if got := promptTexts(t, logPath); len(got) != 2 || got[0] != "hi" || got[1] != "again" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t1" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A restart inside Prompt that cannot resume the session replays the chat with that very
// prompt.
func TestACPRestartLosingTheSessionReplaysWithThatPrompt(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	s, rec, logPath := openFake(t, fakeOpts{agent: "grok", fixture: "grok", scenario: "basic"}, protocol.AgentChatOpen{EngineHistory: h.fetch})
	rec.waitKind(t, protocol.EventSessionReady)
	say(t, s, rec, "t1", "hi")
	s.mu.Lock()
	proc := s.conn.proc
	s.sessionID = "missing" // the agent's store lost it
	s.mu.Unlock()
	proc.Kill(0)
	rec.waitKind(t, protocol.EventError)
	say(t, s, rec, "t2", "again")
	got := promptTexts(t, logPath)
	if len(got) != 2 || got[0] != "hi" || got[1] != fakeHistoryText+"\n\nagain" {
		t.Fatalf("prompts %q", got)
	}
	if h.asked() != "t2" {
		t.Fatalf("history asked for turns %q", h.asked())
	}
}

// A session that resumed has the conversation: no history is asked for.
func TestACPResumedSessionAsksForNoHistory(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	s, rec, logPath := openFake(t, fakeOpts{agent: "agy", fixture: "agy", scenario: "basic"},
		protocol.AgentChatOpen{AgentSessionID: "prev-123", EngineHistory: h.fetch})
	say(t, s, rec, "t1", "hi")
	if got := promptTexts(t, logPath); len(got) != 1 || got[0] != "hi" || h.asked() != "" {
		t.Fatalf("prompts %q, history asked for %q", got, h.asked())
	}
	// Nor does a new chat's first session.
	s, rec, logPath = openFake(t, fakeOpts{agent: "agy", fixture: "agy", scenario: "basic"}, protocol.AgentChatOpen{EngineHistory: h.fetch})
	say(t, s, rec, "t1", "hi")
	if got := promptTexts(t, logPath); len(got) != 1 || got[0] != "hi" || h.asked() != "" {
		t.Fatalf("prompts %q, history asked for %q", got, h.asked())
	}
}

// A fork whose copy cannot be attached to still fails the open: no new session, no replay.
func TestACPFailedForkStillAborts(t *testing.T) {
	h := &fakeHistory{text: fakeHistoryText}
	acct, logPath := fakeAccount(t, fakeOpts{agent: "grok", fixture: "grok"})
	eng, err := NewACPEngine("grok")
	if err != nil {
		t.Fatal(err)
	}
	rec := newRecorder()
	s, err := eng.Open(context.Background(), acct, protocol.AgentChatOpen{Cwd: t.TempDir(), ForkFrom: "forks-to-missing", EngineHistory: h.fetch}, rec.emit)
	if err == nil {
		_ = s.Close()
		t.Fatal("a fork that could not be attached to opened")
	}
	if log := readLog(t, logPath); !strings.Contains(log, "_x.ai/session/fork") || strings.Contains(log, "session/new") || h.asked() != "" {
		t.Fatalf("history asked for %q; log:\n%s", h.asked(), log)
	}
}
