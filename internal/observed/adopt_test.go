package observed

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// noChats is the chat runtime adoption needs up to storing the chat; the rest is unused.
type noChats struct{ Chats }

func (noChats) ResolveTarget(context.Context, *store.ChatSession) {}
func (noChats) ProjectOf(context.Context, store.Task, store.ChatSession) (string, error) {
	return store.DefaultProjectID, nil
}
func (noChats) InitNotesCursor(context.Context, *store.ChatSession) {}

// shutDown is a hub lifetime that has ended: it starts no work.
type shutDown struct{}

func (shutDown) Go(func(context.Context)) bool { return false }

// Adoption snapshots the session's transcript without starting a watch on a session it
// is about to hand over, and keeps no cached copy of it.
func TestFinishAdoptSnapshotsWithoutWatching(t *testing.T) {
	t.Parallel()
	s, f, st, _ := newTestService(t)
	s.d.Chats = noChats{}
	answerTranscript(t, f, protocol.AgentChatEvent{Seq: 1, Kind: protocol.EventMessage, Text: "a"})
	tk, _ := st.GetTask(context.Background(), "t1")
	// The fake store refuses the chat, so adoption stops after the snapshot.
	_, _ = s.finishAdopt(context.Background(), tk, protocol.ObservedAdoptResult{OK: true, SessionID: "e1"}, true)
	sent := f.TakeType(protocol.MsgObservedTranscript)
	if len(sent) != 1 {
		t.Fatalf("transcript requests = %d, want 1", len(sent))
	}
	if req, ok := sent[0].Payload.(protocol.ObservedTranscriptRequest); !ok || req.Watch {
		t.Fatalf("transcript request = %+v, want one that does not watch", sent[0].Payload)
	}
	s.transcripts.mu.Lock()
	defer s.transcripts.mu.Unlock()
	if _, cached := s.transcripts.byTask["t1"]; cached {
		t.Fatal("adoption's snapshot was cached as a viewed transcript")
	}
}

// An "Adopt when idle" armed after the hub began shutting down is not left armed: its
// poll loop never started, so nothing would ever finish or clear it.
func TestArmPendingAdoptAtShutdownLeavesNoWatch(t *testing.T) {
	t.Parallel()
	s, _, st, _ := newTestService(t)
	s.d.Background = shutDown{}
	tk, _ := st.GetTask(context.Background(), "t1")
	if s.armPendingAdopt(tk, store.Cause{}) {
		t.Fatal("armed a watch whose poll loop did not start")
	}
	if got := s.PendingAdopts(); len(got) != 0 {
		t.Fatalf("pending adopts = %v, want none", got)
	}
}
