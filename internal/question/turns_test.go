package question

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

type stubTranscriptObserved struct {
	recordingObserved
	res protocol.ObservedTranscript
	err error
}

func (o *stubTranscriptObserved) Transcript(context.Context, string) (protocol.ObservedTranscript, error) {
	return o.res, o.err
}

func TestEarlierTurnsManagedChat(t *testing.T) {
	t.Parallel()
	s, st := newTestService(t)
	chat := newTestChat(t, st, "claude")

	var seq int64
	add := func(ev protocol.AgentChatEvent) {
		t.Helper()
		seq++
		ev.ChatID, ev.Seq = chat.ID, seq
		ev.At = time.Date(2026, 12, 11, 18, 0, int(seq), 0, time.UTC)
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendChatEvent(t.Context(), store.ChatEvent{
			ChatID: chat.ID, Seq: seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}

	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "Compare designs A and B"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "Design A uses a progress bar. Design B uses a fixed step track."})
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: hubchat.NotePrefix + " internal system note"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, ParentToolCallID: "sub-1", Text: "subagent chatter"})
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "Does B handle Grok?"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "Yes, B handles Grok too. Which do you want?"})

	q, err := st.CreateQuestion(t.Context(), store.Question{
		ChatID:    chat.ID,
		Kind:      store.QuestionKindQuestion,
		Source:    store.QuestionSourceProse,
		Prompt:    "Which do you want?",
		Context:   "Yes, B handles Grok too. Which do you want?",
		AllowText: true,
		Status:    store.QuestionOpen,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.EarlierTurns(t.Context(), q.ID, 0)
	if err != nil {
		t.Fatalf("EarlierTurns: %v", err)
	}
	if !res.Available || res.Truncated {
		t.Fatalf("unexpected availability/truncation: %+v", res)
	}
	if len(res.Turns) != 3 {
		t.Fatalf("turns = %d (%+v), want 3 (current closing assistant message excluded)", len(res.Turns), res.Turns)
	}
	if res.Turns[0].Role != TurnRoleUser || res.Turns[0].Text != "Compare designs A and B" {
		t.Errorf("turn 0 = %+v", res.Turns[0])
	}
	if res.Turns[1].Role != TurnRoleAssistant || res.Turns[1].Text != "Design A uses a progress bar. Design B uses a fixed step track." {
		t.Errorf("turn 1 = %+v", res.Turns[1])
	}
	if res.Turns[2].Role != TurnRoleUser || res.Turns[2].Text != "Does B handle Grok?" {
		t.Errorf("turn 2 = %+v", res.Turns[2])
	}

	// Respect limit and mark truncated when older turns were trimmed.
	limited, err := s.EarlierTurns(t.Context(), q.ID, 2)
	if err != nil {
		t.Fatalf("EarlierTurns(limit=2): %v", err)
	}
	if !limited.Truncated || len(limited.Turns) != 2 || limited.Turns[0].Role != TurnRoleAssistant {
		t.Fatalf("limited = %+v, want 2 truncated turns", limited)
	}
}

// A chat longer than the scan window yields the turns just before the question, not
// the ones it started with.
func TestEarlierTurnsLongChatReadsNewest(t *testing.T) {
	t.Parallel()
	s, st := newTestService(t)
	chat := newTestChat(t, st, "claude")
	var seq int64
	add := func(ev protocol.AgentChatEvent) {
		t.Helper()
		seq++
		ev.ChatID, ev.Seq = chat.ID, seq
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendChatEvent(t.Context(), store.ChatEvent{
			ChatID: chat.ID, Seq: seq, Kind: ev.Kind, JSON: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
	}
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "the very first ask"})
	for range chatEventScanLimit {
		add(protocol.AgentChatEvent{Kind: protocol.EventStatus})
	}
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "the latest ask"})
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "Done. Ship it?"})
	q, err := st.CreateQuestion(t.Context(), store.Question{
		ChatID: chat.ID, Kind: store.QuestionKindQuestion, Source: store.QuestionSourceProse,
		Prompt: "Ship it?", Context: "Done. Ship it?", AllowText: true, Status: store.QuestionOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.EarlierTurns(t.Context(), q.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Turns) != 1 || res.Turns[0].Text != "the latest ask" {
		t.Fatalf("turns = %+v, want only the latest ask", res.Turns)
	}
}

func TestEarlierTurnsObservedSession(t *testing.T) {
	t.Parallel()
	obs := &stubTranscriptObserved{
		res: protocol.ObservedTranscript{
			ExternalID: "ext-1",
			Available:  true,
			Events: []protocol.AgentChatEvent{
				{Seq: 1, Kind: protocol.EventUserMessage, Text: "Redesign sign-in"},
				{Seq: 2, Kind: protocol.EventMessage, Text: "Here are A and B."},
				{Seq: 3, Kind: protocol.EventUserMessage, Text: "Which do you recommend?"},
				{Seq: 4, Kind: protocol.EventMessage, Text: "I'd pick B. Which do you want?"},
			},
		},
	}
	s, st := newTestService(t)
	s.observed = obs
	if err := st.UpsertWorker(t.Context(), store.Worker{ID: "w1", SID: "mw0001", Name: "bocabox", Status: store.WorkerOnline}); err != nil {
		t.Fatal(err)
	}
	task := store.Task{
		ID:         "task-ext-1",
		SID:        "text01",
		ProjectID:  store.DefaultProjectID,
		WorkerID:   "w1",
		ExternalID: "ext-1",
		Agent:      "claude",
		Origin:     protocol.TaskOriginExternal,
		Status:     protocol.TaskStatusWaitingInput,
		Title:      "Sign-in dialog",
	}
	if err := st.CreateTask(t.Context(), task); err != nil {
		t.Fatal(err)
	}
	q, err := st.CreateQuestion(t.Context(), store.Question{
		TaskID:    task.ID,
		WorkerID:  "w1",
		Agent:     "claude",
		Kind:      store.QuestionKindQuestion,
		Source:    store.QuestionSourceProse,
		Prompt:    "Which do you want?",
		Context:   "I'd pick B. Which do you want?",
		AllowText: true,
		Status:    store.QuestionOpen,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.EarlierTurns(t.Context(), q.ID, 0)
	if err != nil {
		t.Fatalf("EarlierTurns observed: %v", err)
	}
	if !res.Available || len(res.Turns) != 3 || res.Turns[1].Text != "Here are A and B." {
		t.Fatalf("observed turns = %+v", res)
	}

	// Unavailable transcript reports the reason cleanly.
	obs.res = protocol.ObservedTranscript{ExternalID: "ext-1", Available: false, Reason: "machine offline"}
	unavail, err := s.EarlierTurns(t.Context(), q.ID, 0)
	if err != nil || unavail.Available || unavail.Reason != "machine offline" {
		t.Fatalf("unavailable turns = %+v, err=%v", unavail, err)
	}
}
