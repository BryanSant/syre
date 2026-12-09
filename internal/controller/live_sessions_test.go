package controller

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// A running task behind more finished work than one page holds is still found by
// Pause, Stop and Resume everything.
func TestLiveSessionsFindOldRunningTask(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w-1", "box")
	old := time.Now().Add(-time.Hour).UTC()
	if err := th.st.CreateTask(ctx, store.Task{ID: "t-old", WorkerID: "w-1", Agent: "mock", Prompt: "p", Workdir: "/w",
		Status: protocol.TaskStatusRunning, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		if err := th.st.CreateTask(ctx, store.Task{ID: fmt.Sprintf("t-done-%d", i), WorkerID: "w-1", Agent: "mock", Prompt: "p", Workdir: "/w",
			Status: protocol.TaskStatusCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	for _, workerID := range []string{"", "w-1"} {
		tasks, _ := th.h.liveSessions(ctx, workerID)
		if len(tasks) != 1 || tasks[0].ID != "t-old" {
			t.Fatalf("liveSessions(%q) = %d tasks, want only t-old", workerID, len(tasks))
		}
	}
}

type failingTaskListStore struct{ store.Store }

func (failingTaskListStore) ListTasks(context.Context, protocol.TaskStatus, string, int) ([]store.Task, error) {
	return nil, errors.New("disk I/O error")
}

func (failingTaskListStore) CountProjectSlotTasks(context.Context, []protocol.TaskStatus) (map[string]int, error) {
	return nil, errors.New("disk I/O error")
}

// When live work cannot be counted, a capped project counts as full instead of
// letting its cap be exceeded.
func TestProjectCapsFailClosed(t *testing.T) {
	t.Parallel()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := NewHub(failingTaskListStore{st}, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = st.Close()
	})
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: "Capped", MaxConcurrent: 1}); err != nil {
		t.Fatal(err)
	}
	projs, _ := st.ListProjects(ctx)
	p := projs[len(projs)-1]
	if _, full := h.projectFull(ctx, p.ID); !full {
		t.Fatal("a capped project with uncountable work is not full")
	}
}
