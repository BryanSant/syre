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
	t.Parallel()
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

// GET /api/chats/{id}/events?q= searches a 5,001-event chat over user text and agent prose
// (tool output off by default, enabled with tools=1) and returns exact seqs and offsets.
func TestChatEventsAPISearch5k(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{ID: "c-5k", Title: "5k", Backend: store.ChatBackendAgent, Status: protocol.ChatStatusIdle}); err != nil {
		t.Fatal(err)
	}
	const turns = 1667 // 3 events each = 5,001 events
	var seq int64
	for i := 0; i < turns; i++ {
		turnID := fmt.Sprintf("t-%d", i)
		uText := fmt.Sprintf("Question %d", i)
		if i == 1 {
			uText = "Early Zephyr prompt"
		}
		aText := fmt.Sprintf("Answer %d.", i)
		if i == 1665 {
			aText = "Late zephyr reply"
		}
		evs := []protocol.AgentChatEvent{
			{ChatID: "c-5k", TurnID: turnID, Seq: seq + 1, Kind: protocol.EventUserMessage, Text: uText},
			{ChatID: "c-5k", TurnID: turnID, Seq: seq + 2, Kind: protocol.EventMessage, MessageID: fmt.Sprintf("m-%d", i), Text: aText},
			{ChatID: "c-5k", TurnID: turnID, Seq: seq + 3, Kind: protocol.EventTurnEnd, StopReason: "end_turn"},
		}
		if i == 500 {
			evs[2] = protocol.AgentChatEvent{
				ChatID:   "c-5k",
				TurnID:   turnID,
				Seq:      seq + 3,
				Kind:     protocol.EventToolCall,
				ToolCall: &protocol.AgentToolCall{ID: "tc-500", Name: "Bash", Output: "zephyr in tool output", Status: "completed"},
			}
		}
		for _, ev := range evs {
			b, _ := json.Marshal(ev)
			if _, err := cs.st.AppendChatEvent(ctx, store.ChatEvent{ChatID: "c-5k", Seq: ev.Seq, TurnID: ev.TurnID, Kind: ev.Kind, JSON: string(b)}); err != nil {
				t.Fatal(err)
			}
		}
		seq += 3
	}

	search := func(query string) store.ChatEventSearchResult {
		t.Helper()
		code, raw := cs.api(t, http.MethodGet, "/api/chats/c-5k/events?"+query, nil)
		if code != http.StatusOK {
			t.Fatalf("GET events?%s = %d %s", query, code, raw)
		}
		var out store.ChatEventSearchResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Default search finds user text and agent prose across all 5,001 events, excluding tool output.
	res := search("q=zephyr")
	if res.Total != 2 || len(res.Matches) != 2 {
		t.Fatalf("search(zephyr) = %+v, want 2 matches", res)
	}
	if res.Matches[0].Seq != 4 || res.Matches[0].Offset != 3 || res.Matches[0].Kind != protocol.EventUserMessage {
		t.Fatalf("first match = %+v, want seq=4 offset=3 user_message", res.Matches[0])
	}
	if res.Matches[1].Seq != 4997 || res.Matches[1].Offset != 4996 || res.Matches[1].Kind != protocol.EventMessage {
		t.Fatalf("second match = %+v, want seq=4997 offset=4996 message", res.Matches[1])
	}

	// Seeking to the first match's offset returns that event in the page.
	page := cs.eventsPage(t, "c-5k", fmt.Sprintf("offset=%d&limit=1", res.Matches[0].Offset))
	if len(page.Events) != 1 || page.Events[0].Seq != res.Matches[0].Seq {
		t.Fatalf("seek to match offset returned %+v", page.Events)
	}

	// tools=1 includes tool output too.
	withTools := search("q=zephyr&tools=1")
	if withTools.Total != 3 || len(withTools.Matches) != 3 || withTools.Matches[1].Kind != protocol.EventToolCall {
		t.Fatalf("search(zephyr, tools=1) = %+v, want 3 matches including tool_call", withTools)
	}

	// Unknown chat returns 404.
	if code, _ := cs.api(t, http.MethodGet, "/api/chats/missing/events?q=zephyr", nil); code != http.StatusNotFound {
		t.Fatalf("missing chat search = %d, want 404", code)
	}
}
