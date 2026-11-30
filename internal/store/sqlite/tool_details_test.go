package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestChatToolDetailMergeAndBudget(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.HasChatToolDetail(ctx, "c1", "tc1"); ok || err != nil {
		t.Fatalf("has before any = %v, %v", ok, err)
	}
	// The call's start carries the input, its result the files: both are kept.
	if ok, err := st.UpsertChatToolDetail(ctx, store.ChatToolDetail{ChatID: "c1", ToolCallID: "tc1", Seq: 3, Input: "full input"}, 1000); !ok || err != nil {
		t.Fatalf("upsert input = %v, %v", ok, err)
	}
	if ok, err := st.UpsertChatToolDetail(ctx, store.ChatToolDetail{ChatID: "c1", ToolCallID: "tc1", Seq: 5, FilesJSON: `[{"path":"/a"}]`}, 1000); !ok || err != nil {
		t.Fatalf("upsert files = %v, %v", ok, err)
	}
	d, err := st.GetChatToolDetail(ctx, "c1", "tc1")
	if err != nil || d.Input != "full input" || d.FilesJSON != `[{"path":"/a"}]` || d.Seq != 3 {
		t.Fatalf("merged = %+v, %v", d, err)
	}
	// Past the chat's budget nothing more is stored.
	if ok, err := st.UpsertChatToolDetail(ctx, store.ChatToolDetail{ChatID: "c1", ToolCallID: "tc2", Seq: 7, Input: strings.Repeat("x", 990)}, 1000); ok || err != nil {
		t.Fatalf("over budget = %v, %v", ok, err)
	}
	if _, err := st.GetChatToolDetail(ctx, "c1", "tc2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("over-budget call stored: %v", err)
	}
	// A call that has detail keeps it when an update would not fit.
	if ok, _ := st.UpsertChatToolDetail(ctx, store.ChatToolDetail{ChatID: "c1", ToolCallID: "tc1", Input: strings.Repeat("y", 2000)}, 1000); !ok {
		t.Fatal("existing detail reported missing")
	}
	if d, _ := st.GetChatToolDetail(ctx, "c1", "tc1"); d.Input != "full input" {
		t.Fatalf("over-budget update applied: %q", d.Input)
	}
	if err := st.DeleteChatSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.HasChatToolDetail(ctx, "c1", "tc1"); ok {
		t.Fatal("detail outlived its chat")
	}
}

func TestCompactChatsDropsToolDetail(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	idle, seq := seedChat(t, st, protocol.ChatStatusIdle)
	appendChat(t, st, idle, seq, daysAgo(60), turnKinds...) // seq 1..9; tool calls at 4, 5
	old := *seq
	appendChat(t, st, idle, seq, daysAgo(5), turnKinds...) // recent: kept
	for id, s := range map[string]int64{"old": 4, "recent": old + 4} {
		if ok, err := st.UpsertChatToolDetail(ctx, store.ChatToolDetail{ChatID: idle, ToolCallID: id, Seq: s, Input: "x"}, store.ChatToolDetailBudget); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	compactAll(t, st, store.CompactChats, store.DefaultRetention, 50)
	if ok, _ := st.HasChatToolDetail(ctx, idle, "old"); ok {
		t.Fatal("compacted call kept its detail")
	}
	if ok, _ := st.HasChatToolDetail(ctx, idle, "recent"); !ok {
		t.Fatal("recent call lost its detail")
	}
	stats, err := st.StorageStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Breakdown) == 0 {
		t.Fatal("no breakdown")
	}
}
