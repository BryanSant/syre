package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// An observed session that ended by its own report stays ended when its worker reports
// it again without new work (a restarted syred reading its old records, SYR-78NFF); new
// work brings it back. One the hub ended itself (its worker reconnected) comes back
// whenever the worker still reports it open.
func TestObservedSessionStaysDoneWithoutNewActivity(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")
	report := func(id, status, activity string) string {
		t.Helper()
		th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
			ExternalID: id, Agent: "agy", Cwd: "/w", Status: status, Source: "transcript", Activity: activity,
		})
		task, err := th.st.GetExternalTask(ctx, "w-obs", id)
		if err != nil {
			t.Fatal(err)
		}
		return task.Status
	}

	report("a", "idle", protocol.ActivityNone)
	if got := report("a", "done", protocol.ActivityNone); got != protocol.TaskStatusCompleted {
		t.Fatalf("done: %s", got)
	}
	if got := report("a", "idle", protocol.ActivityNone); got != protocol.TaskStatusCompleted {
		t.Fatalf("an ended session was reopened without new work: %s", got)
	}
	if got := report("a", "working", protocol.ActivityNew); got != protocol.TaskStatusRunning {
		t.Fatalf("a new prompt did not reopen it: %s", got)
	}

	// Ended by the hub (the worker's hello ends every open observed session): the
	// worker's report that it is still open brings it back.
	report("b", "idle", protocol.ActivityNone)
	task, _ := th.st.GetExternalTask(ctx, "w-obs", "b")
	if _, err := th.h.setTaskStatus(ctx, task.ID, protocol.TaskStatusCompleted, "session ended before reconnect", "", nil, causeWorker); err != nil {
		t.Fatal(err)
	}
	if got := report("b", "idle", protocol.ActivityNone); got != protocol.TaskStatusIdle {
		t.Fatalf("a still open session stayed ended after a reconnect: %s", got)
	}

	// Older workers and hooks send no activity: they reopen as before.
	report("c", "done", protocol.ActivityNone)
	if got := report("c", "idle", ""); got != protocol.TaskStatusIdle {
		t.Fatalf("a report without activity did not reopen: %s", got)
	}
}

func TestObservedSessionTitleRetitleAndPush(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	th.connectWorker(t, testWorkerInfo("w-obs", "dev-mac"), nil, "w-obs")

	rec := &pushRecorder{}
	th.h.push.send = rec.send
	p256, auth := fakeBrowserKeys(t)
	if err := th.st.UpsertPushSubscription(ctx, store.PushSubscription{
		Endpoint: "https://push.example/dev", P256DH: p256, Auth: auth,
	}); err != nil {
		t.Fatal(err)
	}

	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: "transcript",
		Title: "Run the demo unit tests",
	})
	task, err := th.st.GetExternalTask(ctx, "w-obs", "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Title != "Run the demo unit tests" || task.Summary != "" {
		t.Fatalf("initial task: title=%q summary=%q", task.Title, task.Summary)
	}

	// Retitling updates Task.Title live without touching Summary.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "working", Source: "transcript",
		Title: "Fix the failing demo tests",
	})
	task, err = th.st.GetExternalTask(ctx, "w-obs", "claude-1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Title != "Fix the failing demo tests" || task.Summary != "" {
		t.Fatalf("retitled task: title=%q summary=%q", task.Title, task.Summary)
	}

	// Completing the observed session pushes with the session's title.
	th.h.handleExternalSession(ctx, "w-obs", protocol.ExternalSessionPayload{
		ExternalID: "claude-1", Agent: "claude", Cwd: "/w", Status: "done", Source: "transcript",
		Title: "Fix the failing demo tests",
	})
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.all()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := rec.all()
	if len(got) != 1 || got[0]["title"] != "Fix the failing demo tests is done" {
		t.Fatalf("push notifications = %+v", got)
	}
}
