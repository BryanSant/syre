package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func mustNoDanglingTaskRefs(t *testing.T, st *SQLiteStore) {
	t.Helper()
	var n int
	err := st.db.QueryRow(`
		SELECT COUNT(1) FROM tasks
		WHERE (repo_id != '' AND repo_id NOT IN (SELECT id FROM repos))
		   OR (worker_id IS NOT NULL AND worker_id NOT IN (SELECT id FROM workers))
	`).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d task(s) have dangling references", n)
	}
}

func TestDeleteWorkerClearsTaskReferences(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.UpsertWorker(ctx, store.Worker{ID: "w1", Name: "w1", HostGroup: "g", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRepo(ctx, store.Repo{ID: "r1", ProjectIDs: []string{store.DefaultProjectID}, Name: "r", RemoteURL: "https://github.com/org/r.git"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(ctx, store.Task{ID: "t1", WorkerID: "w1", RepoID: "r1", Agent: "claude", Workdir: "/r", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteWorker(ctx, "w1"); err != nil {
		t.Fatal(err)
	}
	mustNoDanglingTaskRefs(t, st)
	got, err := st.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// Repo is project-owned (not worker-owned), so deleting a worker unlinks worker_id only.
	if got.WorkerID != "" || got.RepoID != "r1" {
		t.Fatalf("unexpected task refs after worker delete: %+v", got)
	}

	if err := st.DeleteRepo(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	mustNoDanglingTaskRefs(t, st)
	got, err = st.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.RepoID != "" {
		t.Fatalf("task repo_id not cleared on repo delete: %+v", got)
	}
}

func TestAppendChatMessageIsAtomic(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateChatSession(ctx, store.ChatSession{ID: "s1", Title: "t", Provider: "openai", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	// Happy path: message stored and session bumped.
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.AppendChatMessage(ctx, store.ChatMessage{SessionID: "s1", Role: "user", Content: "hi", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	cs, _ := st.GetChatSession(ctx, "s1")
	if !cs.UpdatedAt.Equal(at) {
		t.Fatalf("session updated_at not bumped: %v", cs.UpdatedAt)
	}

	// Make the session bump fail: the message insert must roll back with it.
	if _, err := st.db.ExecContext(ctx, `
		CREATE TRIGGER fail_bump BEFORE UPDATE OF updated_at ON chat_sessions
		BEGIN SELECT RAISE(ABORT, 'boom'); END
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendChatMessage(ctx, store.ChatMessage{SessionID: "s1", Role: "user", Content: "lost"}); err == nil {
		t.Fatal("expected error when the session update fails")
	}
	msgs, err := st.ListChatMessages(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Content != "hi" {
		t.Fatalf("insert was not rolled back: %+v", msgs)
	}
}
