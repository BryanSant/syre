package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

type chatEventsPage struct {
	Events  []protocol.AgentChatEvent `json:"events"`
	LastSeq int64                     `json:"last_seq"`
	Offset  int64                     `json:"offset"`
	History store.ChatEventSpan       `json:"history"`
}

func (cs *chatServer) eventsPage(t *testing.T, chatID, query string) chatEventsPage {
	t.Helper()
	code, raw := cs.api(t, http.MethodGet, "/api/chats/"+chatID+"/events?"+query, nil)
	if code != http.StatusOK {
		t.Fatalf("GET events?%s = %d %s", query, code, raw)
	}
	var p chatEventsPage
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// The events API pages a long chat backwards from the end (before_seq), jumps to a
// position (offset), and reports the chat's span and where each page sits in it.
func TestChatEventsAPIPagesBackwards(t *testing.T) {
	cs := newChatServer(t)
	ctx := context.Background()
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{ID: "c-long", Title: "long", Backend: store.ChatBackendAgent, Status: protocol.ChatStatusIdle}); err != nil {
		t.Fatal(err)
	}
	// Seqs 2, 4, ..., 500: 250 events.
	for i := 1; i <= 250; i++ {
		ev := protocol.AgentChatEvent{ChatID: "c-long", Seq: int64(2 * i), Kind: protocol.EventNotice, Text: fmt.Sprintf("n%d", i)}
		b, _ := json.Marshal(ev)
		if _, err := cs.st.AppendChatEvent(ctx, store.ChatEvent{ChatID: "c-long", Seq: ev.Seq, Kind: ev.Kind, JSON: string(b)}); err != nil {
			t.Fatal(err)
		}
	}
	wantSpan := store.ChatEventSpan{FirstSeq: 2, LastSeq: 500, Total: 250}

	tail := cs.eventsPage(t, "c-long", "before_seq=0&limit=100")
	if len(tail.Events) != 100 || tail.Events[0].Seq != 302 || tail.Events[99].Seq != 500 || tail.Offset != 150 || tail.History != wantSpan {
		t.Fatalf("tail page: n=%d first=%d offset=%d history=%+v", len(tail.Events), tail.Events[0].Seq, tail.Offset, tail.History)
	}
	older := cs.eventsPage(t, "c-long", "before_seq=302&limit=100")
	if len(older.Events) != 100 || older.Events[0].Seq != 102 || older.Events[99].Seq != 300 || older.Offset != 50 {
		t.Fatalf("older page: n=%d first=%d offset=%d", len(older.Events), older.Events[0].Seq, older.Offset)
	}
	first := cs.eventsPage(t, "c-long", "before_seq=102&limit=100")
	if len(first.Events) != 50 || first.Events[0].Seq != 2 || first.Offset != 0 {
		t.Fatalf("first page: n=%d offset=%d", len(first.Events), first.Offset)
	}
	if none := cs.eventsPage(t, "c-long", "before_seq=2&limit=100"); len(none.Events) != 0 || none.History != wantSpan {
		t.Fatalf("before the start: %+v", none)
	}

	at := cs.eventsPage(t, "c-long", "offset=120&limit=10")
	if len(at.Events) != 10 || at.Events[0].Seq != 242 || at.Offset != 120 {
		t.Fatalf("offset page: n=%d first=%d offset=%d", len(at.Events), at.Events[0].Seq, at.Offset)
	}

	// Forward paging is unchanged, and an empty page sits at the end.
	fwd := cs.eventsPage(t, "c-long", "after_seq=496")
	if len(fwd.Events) != 2 || fwd.LastSeq != 500 || fwd.Offset != 248 {
		t.Fatalf("forward page: %+v", fwd)
	}
	if end := cs.eventsPage(t, "c-long", "after_seq=500"); len(end.Events) != 0 || end.LastSeq != 500 || end.Offset != 250 {
		t.Fatalf("empty forward page: %+v", end)
	}
}
