package snapshot_test

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/tokenbudget"
)

// The raw-tail replay keeps whole turns, newest first, within its token budget, shows
// them oldest first, and says which older turns it left out; a newest turn over the
// budget alone keeps its last entries.
func TestHistoryKeepsTheNewestTurnsWithinTheBudget(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	long := strings.Repeat("x", 400) // 100 tokens
	w.chats.transcript = []snapshot.TranscriptEntry{
		{TurnID: "t1", Kind: snapshot.TranscriptUser, Text: "first " + long},
		{TurnID: "t1", Kind: snapshot.TranscriptAssistant, Text: "done one"},
		{TurnID: "t2", Kind: snapshot.TranscriptUser, Text: "second"},
		{TurnID: "t2", Kind: snapshot.TranscriptNote, Text: "a note"},
		{TurnID: "t2", Kind: snapshot.TranscriptTool, Text: "Edit a.go a.go"},
		{TurnID: "t3", Kind: snapshot.TranscriptUser, Text: "third"},
		{TurnID: "t3", Kind: snapshot.TranscriptAssistant, Text: "done three"},
	}
	info := snapshot.ChatInfo{ID: "chat-1", SID: "c1abc"}
	h, err := w.svc.History(ctx, info, nil, 0, 40)
	if err != nil {
		t.Fatal(err)
	}
	if h.Total != 3 || h.Omitted != 1 || len(h.Turns) != 2 || h.Turns[0].N != 2 || h.Turns[1].N != 3 || h.Tokens > 40 {
		t.Fatalf("history %+v", h)
	}
	p := h.Preamble("Moved. ")
	for _, want := range []string{`<syre-session-history chat="c1abc">`, "Moved. Below is that conversation", "(Older turns 1..1 of 3",
		"--- turn 2\n[user] second\n[note] a note\n[tool] Edit a.go a.go\n--- turn 3\n[user] third\n[assistant] done three\n</syre-session-history>"} {
		if !strings.Contains(p, want) {
			t.Fatalf("preamble lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "[user] first") {
		t.Fatalf("the oldest turn is in:\n%s", p)
	}
	// Everything fits a large budget: no pointer line.
	if h, _ := w.svc.History(ctx, info, nil, 0, 10_000); h.Omitted != 0 || len(h.Turns) != 3 || strings.Contains(h.Preamble(""), "Older turns") {
		t.Fatalf("history %+v", h)
	}
	// A newest turn alone over the budget keeps its last entries.
	w.chats.transcript = append(w.chats.transcript, snapshot.TranscriptEntry{TurnID: "t4", Kind: snapshot.TranscriptUser, Text: "fourth"},
		snapshot.TranscriptEntry{TurnID: "t4", Kind: snapshot.TranscriptAssistant, Text: long})
	h, _ = w.svc.History(ctx, info, nil, 0, 105)
	if h.Omitted != 3 || len(h.Turns) != 1 || h.Turns[0].N != 4 || len(h.Turns[0].Entries) != 1 || h.Tokens > 105 {
		t.Fatalf("history %+v", h)
	}
	if got := tokenbudget.Estimate(strings.Join(h.Turns[0].Entries, "\n")); got > 110 {
		t.Fatalf("kept %d tokens", got)
	}
}

// A replay for the prompt of a turn leaves that turn out (its prompt and notes go with the
// prompt itself), and says when the turn's prompt already carries a history.
func TestHistoryBeforeLeavesTheTurnOut(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.chats.transcript = []snapshot.TranscriptEntry{
		{TurnID: "t1", Kind: snapshot.TranscriptUser, Text: "first"},
		{TurnID: "t1", Kind: snapshot.TranscriptAssistant, Text: "done one"},
		{TurnID: "t2", Kind: snapshot.TranscriptUser, Text: "second"},
		{TurnID: "t2", Kind: snapshot.TranscriptNote, Text: "a note"},
	}
	info := snapshot.ChatInfo{ID: "chat-1", SID: "c1abc"}
	h, carried, err := w.svc.HistoryBefore(ctx, info, "t2")
	if err != nil || carried {
		t.Fatalf("carried %v, err %v", carried, err)
	}
	if h.Total != 1 || len(h.Turns) != 1 || h.Budget != snapshot.DefaultReplayTokens {
		t.Fatalf("history %+v", h)
	}
	if p := h.Preamble("New session. "); !strings.Contains(p, "[assistant] done one") || strings.Contains(p, "second") || strings.Contains(p, "a note") {
		t.Fatalf("preamble:\n%s", p)
	}
	// No turn named: the whole conversation.
	if h, _, _ := w.svc.HistoryBefore(ctx, info, ""); len(h.Turns) != 2 {
		t.Fatalf("history %+v", h)
	}
	// The turn's prompt already carries a history (a fork's, a machine switch's).
	w.chats.transcript = append(w.chats.transcript, snapshot.TranscriptEntry{TurnID: "t2", Kind: snapshot.TranscriptNote,
		Text: h.Preamble("Forked. ")})
	if _, carried, _ := w.svc.HistoryBefore(ctx, info, "t2"); !carried {
		t.Fatal("a turn whose note is a history is not reported as carrying one")
	}
	if _, carried, _ := w.svc.HistoryBefore(ctx, info, "t1"); carried {
		t.Fatal("another turn's history counts")
	}
}
