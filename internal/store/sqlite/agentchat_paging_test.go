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
