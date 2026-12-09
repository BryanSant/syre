package controller

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A long chat's latest turn is read from its end: the last answer (a cross-review's
// verdict) and an attempt's usage come from the newest events, not the oldest 5000.
func TestLongChatIsReadFromItsEnd(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := th.st.CreateChatSession(ctx, store.ChatSession{ID: "c-long", Backend: store.ChatBackendAgent, Status: protocol.ChatStatusIdle, CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	seq := int64(0)
	add := func(ev protocol.AgentChatEvent, at time.Time) {
		t.Helper()
		seq++
		ev.ChatID, ev.Seq = "c-long", seq
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := th.st.AppendChatEvent(ctx, store.ChatEvent{ChatID: "c-long", Seq: seq, Kind: ev.Kind, JSON: string(raw), CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "first"}, t0)
	add(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "VERDICT: changes requested"}, t0)
	add(protocol.AgentChatEvent{Kind: protocol.EventUsage, Usage: &protocol.AgentTokenUsage{InputTokens: 100, OutputTokens: 10}}, t0)
	for range 5100 {
		add(protocol.AgentChatEvent{Kind: protocol.EventStatus}, t0)
	}
	late := t0.Add(time.Hour)
	add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "again"}, late)
	add(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "VERDICT: "}, late)
	add(protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, Text: "approved"}, late)
	add(protocol.AgentChatEvent{Kind: protocol.EventUsage, Usage: &protocol.AgentTokenUsage{InputTokens: 7, OutputTokens: 3}}, late)

	if got := th.h.lastAssistantText(ctx, "c-long"); got != "VERDICT: approved" {
		t.Fatalf("last answer = %q, want the latest turn's", got)
	}
	if in, out, _ := th.h.attemptUsage(ctx, "c-long", &late); in != 7 || out != 3 {
		t.Fatalf("usage since the late attempt = %d/%d, want 7/3", in, out)
	}
	if in, out, _ := th.h.attemptUsage(ctx, "c-long", nil); in != 107 || out != 13 {
		t.Fatalf("whole-chat usage = %d/%d, want 107/13", in, out)
	}
}
