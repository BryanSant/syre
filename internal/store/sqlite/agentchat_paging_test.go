package sqlite

import (
	"context"
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func seqsOf(evs []store.ChatEvent) []int64 {
	out := make([]int64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

// Backward paging walks a chat with gaps in its seqs from the end to the start, and the
// span and counts size it.
func TestChatEventsPageBackwards(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	// Seqs 1..10 without 4 and 7 (coalescing and compaction leave gaps).
	var want []int64
	for seq := int64(1); seq <= 10; seq++ {
		if seq == 4 || seq == 7 {
			continue
		}
		appendEv(t, st, seq, "t1", protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: "n"})
		want = append(want, seq)
	}

	sp, err := st.ChatEventSpan(ctx, "c1")
	if err != nil || sp != (store.ChatEventSpan{FirstSeq: 1, LastSeq: 10, Total: 8}) {
		t.Fatalf("span = %+v, %v", sp, err)
	}

	tail, err := st.ListChatEventsBefore(ctx, "c1", 0, 3)
	if err != nil || !slices.Equal(seqsOf(tail), []int64{8, 9, 10}) {
		t.Fatalf("tail = %v, %v", seqsOf(tail), err)
	}
	var got []int64
	before := int64(0)
	for {
		page, err := st.ListChatEventsBefore(ctx, "c1", before, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		got = append(seqsOf(page), got...)
		before = page[0].Seq
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walked back %v, want %v", got, want)
	}

	if n, _ := st.CountChatEventsBefore(ctx, "c1", 8); n != 5 {
		t.Fatalf("count before 8 = %d, want 5", n)
	}
	at, err := st.ListChatEventsAt(ctx, "c1", 4, 3)
	if err != nil || !slices.Equal(seqsOf(at), []int64{6, 8, 9}) {
		t.Fatalf("at offset 4 = %v, %v", seqsOf(at), err)
	}
	if past, _ := st.ListChatEventsAt(ctx, "c1", 99, 3); len(past) != 0 {
		t.Fatalf("past the end = %v", seqsOf(past))
	}
	if empty, _ := st.ChatEventSpan(ctx, "none"); empty != (store.ChatEventSpan{}) {
		t.Fatalf("empty span = %+v", empty)
	}
}

// SearchChatEvents finds case-insensitive matches across user text and agent prose
// (coalescing live message deltas), leaves tool output out unless asked, and reports
// each match's seq and 0-based position in the full event log.
func TestSearchChatEvents(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	appendEv(t, st, 2, "t1", protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "Find the Needle here"})
	appendEv(t, st, 4, "t1", protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "tc1", Name: "Bash", Title: "grep needle", Status: "running"}})
	appendEv(t, st, 6, "t1", protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &protocol.AgentToolCall{ID: "tc1", Name: "Bash", Output: "needle in stdout", Status: "completed"}})
	appendEv(t, st, 8, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: "m1", Text: "No match in this reply"})
	appendEv(t, st, 10, "t1", protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn"})
	appendEv(t, st, 12, "t2", protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: "needle notice ignored"})
	appendEv(t, st, 14, "t2", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m2", Text: "split nee"})
	appendEv(t, st, 16, "t2", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m2", Text: "dle across deltas"})

	res, err := st.SearchChatEvents(ctx, "c1", "needle", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.ChatEventMatch{
		{Seq: 2, Offset: 0, Kind: protocol.EventUserMessage, TurnID: "t1"},
		{Seq: 14, Offset: 6, Kind: protocol.EventMessageDelta, TurnID: "t2"},
	}
	if res.Total != 2 || !slices.Equal(res.Matches, want) {
		t.Fatalf("default search = %+v, want %+v", res, want)
	}

	// Tool calls are included when asked and deduplicated per tool_call.id.
	withTools, err := st.SearchChatEvents(ctx, "c1", "NEEDLE", true)
	if err != nil {
		t.Fatal(err)
	}
	wantTools := []store.ChatEventMatch{
		{Seq: 2, Offset: 0, Kind: protocol.EventUserMessage, TurnID: "t1"},
		{Seq: 4, Offset: 1, Kind: protocol.EventToolCall, TurnID: "t1"},
		{Seq: 14, Offset: 6, Kind: protocol.EventMessageDelta, TurnID: "t2"},
	}
	if withTools.Total != 3 || !slices.Equal(withTools.Matches, wantTools) {
		t.Fatalf("tools search = %+v, want %+v", withTools, wantTools)
	}

	// Blank query returns empty matches, not an error.
	blank, err := st.SearchChatEvents(ctx, "c1", "   ", false)
	if err != nil || blank.Total != 0 || len(blank.Matches) != 0 {
		t.Fatalf("blank search = %+v, %v", blank, err)
	}
}
