package controller

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A machine that dies fails its running task even when 200+ newer tasks ran there.
func TestOrphanHandlingSeesOldRunningTasks(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	if _, err := th.st.EnsureWorker(ctx, store.Worker{ID: "w-1", Name: "box"}); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	if err := th.st.CreateTask(ctx, store.Task{ID: "t-old", SID: "told001", WorkerID: "w-1", Agent: "mock", Status: protocol.TaskStatusRunning, CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	for i := range 210 {
		id := "t-done-" + strconv.Itoa(i)
		if err := th.st.CreateTask(ctx, store.Task{ID: id, SID: "s" + id, WorkerID: "w-1", Agent: "mock", Status: protocol.TaskStatusCompleted, CreatedAt: base.Add(time.Duration(i+1) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	th.h.handleOrphanTasks(ctx, "w-1")
	if got := mustTask(t, th.st, "t-old"); got.Status != protocol.TaskStatusFailed {
		t.Fatalf("old running task is %s, want failed", got.Status)
	}
}
