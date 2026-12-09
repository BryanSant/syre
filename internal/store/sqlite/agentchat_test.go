package sqlite

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestAgentChatSessionRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	cs := store.ChatSession{ID: "c1", Title: "Chat", WorkerID: "w1", Agent: "claude", AccountID: "claude2",
		Model: "opus", Effort: "high", ApprovalMode: "default", Cwd: "~/src", FleetTools: true, MCPTokenHash: "abc"}
	if err := st.CreateChatSession(ctx, cs); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetChatSession(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Backend != store.ChatBackendAgent || got.AccountID != "claude2" || !got.FleetTools || got.MCPTokenHash != "abc" || got.Cwd != "~/src" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	got.Status = protocol.ChatStatusWorking
	got.AgentSessionID = "sess-9"
	got.LastErrorJSON = `{"kind":"exit"}`
	if err := st.UpdateChatSession(ctx, got); err != nil {
		t.Fatal(err)
	}
	byWorker, err := st.ListChatSessionsByWorker(ctx, "w1")
	if err != nil || len(byWorker) != 1 || byWorker[0].AgentSessionID != "sess-9" || byWorker[0].Status != protocol.ChatStatusWorking {
		t.Fatalf("ListChatSessionsByWorker = %+v, %v", byWorker, err)
	}
	if err := st.UpdateChatSession(ctx, store.ChatSession{ID: "missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update missing = %v, want ErrNotFound", err)
	}
}

func appendEv(t *testing.T, st *SQLiteStore, seq int64, turn string, ev protocol.AgentChatEvent) {
	t.Helper()
	ev.ChatID, ev.Seq, ev.TurnID = "c1", seq, turn
	b, _ := json.Marshal(ev)
	ok, err := st.AppendChatEvent(context.Background(), store.ChatEvent{ChatID: "c1", Seq: seq, TurnID: turn, Kind: ev.Kind, JSON: string(b)})
	if err != nil || !ok {
		t.Fatalf("append seq %d: ok=%v err=%v", seq, ok, err)
	}
}

func TestChatEventsPersistAndCoalesce(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	// Turn 1 streams deltas and then sends the complete message.
	t0 := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	t1 := t0.Add(4 * time.Second)
	appendEv(t, st, 1, "t1", protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: "hm", At: t0})
	appendEv(t, st, 2, "t1", protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, Text: "m", At: t1})
	appendEv(t, st, 3, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "Hel", At: t1})
	appendEv(t, st, 4, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "lo", At: t1.Add(time.Second)})
	appendEv(t, st, 5, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "Hello", At: t1.Add(time.Second)})
	appendEv(t, st, 6, "t1", protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: "end_turn", At: t1.Add(2 * time.Second)})
	// Turn 2 has only deltas.
	appendEv(t, st, 7, "t2", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "a", At: t0})
	appendEv(t, st, 8, "t2", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "b", At: t1})

	// Duplicate seq is ignored.
	if ok, err := st.AppendChatEvent(ctx, store.ChatEvent{ChatID: "c1", Seq: 8, Kind: "x", JSON: "{}"}); ok || err != nil {
		t.Fatalf("duplicate append ok=%v err=%v", ok, err)
	}
	if n, _ := st.MaxChatEventSeq(ctx, "c1"); n != 8 {
		t.Fatalf("max seq = %d", n)
	}

	for _, turn := range []string{"t1", "t2"} {
		if err := st.CoalesceChatTurn(ctx, "c1", turn); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := st.ListChatEvents(ctx, "c1", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []protocol.ChatEventKind
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	want := []protocol.ChatEventKind{protocol.EventThoughtDelta, protocol.EventMessage, protocol.EventTurnEnd, protocol.EventMessage}
	if len(kinds) != len(want) {
		t.Fatalf("kinds after coalesce = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds after coalesce = %v, want %v", kinds, want)
		}
	}
	var thought, folded protocol.AgentChatEvent
	_ = json.Unmarshal([]byte(evs[0].JSON), &thought)
	_ = json.Unmarshal([]byte(evs[3].JSON), &folded)
	if thought.Text != "hmm" || folded.Text != "ab" || folded.Kind != protocol.EventMessage || evs[3].Seq != 7 {
		t.Fatalf("folded thought=%+v message=%+v", thought, folded)
	}
	if thought.EndedAt == nil || !thought.EndedAt.Equal(t1) {
		t.Fatalf("folded thought EndedAt = %v, want %v", thought.EndedAt, t1)
	}
	if folded.EndedAt == nil || !folded.EndedAt.Equal(t1) {
		t.Fatalf("folded message EndedAt = %v, want %v", folded.EndedAt, t1)
	}

	// after_seq catch-up.
	tail, _ := st.ListChatEvents(ctx, "c1", 5, 0)
	if len(tail) != 2 || tail[0].Seq != 6 {
		t.Fatalf("after_seq=5 returned %+v", tail)
	}

	// Deleting the session removes its events.
	if err := st.DeleteChatSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListChatEvents(ctx, "c1", 0, 0); len(left) != 0 {
		t.Fatalf("%d events survived session delete", len(left))
	}
}

// A turn interrupted while streaming its second message keeps that message's text:
// only deltas whose own message arrived complete are dropped.
func TestCoalesceKeepsAnInterruptedMessage(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	appendEv(t, st, 1, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m1", Text: "Fir", At: at})
	appendEv(t, st, 2, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m1", Text: "st", At: at})
	appendEv(t, st, 3, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: "m1", Text: "First", At: at})
	appendEv(t, st, 4, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m2", Text: "Sec", At: at})
	appendEv(t, st, 5, "t1", protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, MessageID: "m2", Text: "ond", At: at})
	appendEv(t, st, 6, "t1", protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopCancelled, At: at})
	if err := st.CoalesceChatTurn(ctx, "c1", "t1"); err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListChatEvents(ctx, "c1", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		_ = json.Unmarshal([]byte(e.JSON), &ev)
		got = append(got, fmt.Sprintf("%d:%s:%s", e.Seq, e.Kind, ev.Text))
	}
	want := []string{"3:message:First", "4:message:Second", "6:turn_end:"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after coalesce = %v, want %v", got, want)
	}
}

func TestAgentAccountsUpsert(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	ids := map[string]string{}
	for _, name := range []string{"claude-a", "grok-a"} {
		p, err := st.CreateSubscription(ctx, store.Subscription{
			ID: store.NewSubscriptionID(), Name: name, Provider: name[:len(name)-2], AuthType: protocol.SubscriptionAuthOAuthBundle,
			EncryptedPayload: "enc:v2:x", MaxConcurrentSlots: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = p.ID
	}
	// One row per subscription: a later probe replaces it, whichever keeper ran it.
	for _, a := range []store.AgentAccountRecord{
		{WorkerID: "w1", AccountID: ids["claude-a"], JSON: `{"v":1}`},
		{WorkerID: "w2", AccountID: ids["claude-a"], JSON: `{"v":2}`},
		{WorkerID: "w2", AccountID: ids["grok-a"], JSON: `{}`},
	} {
		if err := st.UpsertAgentAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := st.ListAgentAccounts(ctx)
	if len(all) != 2 {
		t.Fatalf("all accounts = %+v", all)
	}
	for _, a := range all {
		if a.AccountID == ids["claude-a"] && (a.JSON != `{"v":2}` || a.WorkerID != "w2") {
			t.Fatalf("claude row = %+v", a)
		}
	}
	// Deleting the profile drops its row.
	if err := st.DeleteSubscription(ctx, ids["grok-a"]); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.ListAgentAccounts(ctx); len(left) != 1 {
		t.Fatalf("after profile delete = %+v", left)
	}
}

func TestChatSessionTokenTotalsPersistAcrossCompaction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	old := time.Now().UTC().Add(-60 * 24 * time.Hour)
	if err := st.CreateChatSession(ctx, store.ChatSession{
		ID:                "c-tok",
		Title:             "Token chat",
		Backend:           store.ChatBackendAgent,
		Status:            "done",
		InputTokens:       500,
		OutputTokens:      120,
		CacheReadTokens:   4000,
		CacheCreateTokens: 300,
		CreatedAt:         old,
		UpdatedAt:         old,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendChatEvent(ctx, store.ChatEvent{
		ChatID: "c-tok", Seq: 1, TurnID: "t1", Kind: "usage",
		JSON: `{"kind":"usage","usage":{"input_tokens":500,"output_tokens":120}}`, CreatedAt: old,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendChatEvent(ctx, store.ChatEvent{
		ChatID: "c-tok", Seq: 2, TurnID: "t1", Kind: "turn_end",
		JSON: `{"kind":"turn_end","stop_reason":"end_turn"}`, CreatedAt: old,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetChatSession(ctx, "c-tok")
	if err != nil {
		t.Fatal(err)
	}
	if got.InputTokens != 500 || got.OutputTokens != 120 || got.CacheReadTokens != 4000 || got.CacheCreateTokens != 300 {
		t.Fatalf("after create: %+v", got)
	}

	got.InputTokens += 250
	got.OutputTokens += 80
	if err := st.UpdateChatSession(ctx, got); err != nil {
		t.Fatal(err)
	}

	// CompactChats drops usage events of old turns, but session totals must remain intact.
	if _, err := st.CompactHistory(ctx, store.CompactChats, time.Now().UTC(), store.DefaultRetention, 100); err != nil {
		t.Fatal(err)
	}
	after, err := st.GetChatSession(ctx, "c-tok")
	if err != nil {
		t.Fatal(err)
	}
	if after.InputTokens != 750 || after.OutputTokens != 200 || after.CacheReadTokens != 4000 || after.CacheCreateTokens != 300 {
		t.Fatalf("after compact: %+v", after)
	}
}
