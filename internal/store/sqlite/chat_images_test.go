package sqlite

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestChatImagesPutGetBudgetAndDelete(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "c1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	ok, err := st.PutChatImage(ctx, store.ChatImage{
		ChatID: "c1", ImageID: "img1", Seq: 2, MediaType: "image/png", Data: png,
	}, 20)
	if !ok || err != nil {
		t.Fatalf("put img1 = %v, %v", ok, err)
	}
	// Duplicate put is idempotent.
	if ok, err := st.PutChatImage(ctx, store.ChatImage{
		ChatID: "c1", ImageID: "img1", Seq: 2, MediaType: "image/png", Data: png,
	}, 20); !ok || err != nil {
		t.Fatalf("dup put img1 = %v, %v", ok, err)
	}
	got, err := st.GetChatImage(ctx, "c1", "img1")
	if err != nil || got.MediaType != "image/png" || !bytes.Equal(got.Data, png) || got.Seq != 2 {
		t.Fatalf("get img1 = %+v, %v", got, err)
	}
	// Past budget: rejected and not stored.
	if ok, err := st.PutChatImage(ctx, store.ChatImage{
		ChatID: "c1", ImageID: "img2", Seq: 3, MediaType: "image/png", Data: png,
	}, 20); ok || err != nil {
		t.Fatalf("over-budget put = %v, %v", ok, err)
	}
	if _, err := st.GetChatImage(ctx, "c1", "img2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("over-budget image stored: %v", err)
	}
	if err := st.DeleteChatSession(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetChatImage(ctx, "c1", "img1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("image outlived chat: %v", err)
	}
}

func TestCompactChatsDropsChatImages(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	idle, seq := seedChat(t, st, protocol.ChatStatusIdle)
	appendChat(t, st, idle, seq, daysAgo(60), turnKinds...)
	old := *seq
	appendChat(t, st, idle, seq, daysAgo(5), turnKinds...)
	for id, s := range map[string]int64{"old": 4, "recent": old + 4} {
		if ok, err := st.PutChatImage(ctx, store.ChatImage{
			ChatID: idle, ImageID: id, Seq: s, MediaType: "image/png", Data: []byte("png"),
		}, store.ChatImageBudget); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	compactAll(t, st, store.CompactChats, store.DefaultRetention, 50)
	if _, err := st.GetChatImage(ctx, idle, "old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("compacted image kept: %v", err)
	}
	if _, err := st.GetChatImage(ctx, idle, "recent"); err != nil {
		t.Fatalf("recent image lost: %v", err)
	}
}
