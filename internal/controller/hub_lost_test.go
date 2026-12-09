package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func seedRunningTask(t *testing.T, th *testHub, id, workerID, orphanPolicy string) {
	t.Helper()
	task := store.Task{
		ID: id, WorkerID: workerID, Agent: "mock", Workdir: "/r",
		Status: protocol.TaskStatusRunning, OrphanPolicy: orphanPolicy,
	}
	if err := th.st.CreateTaskWithStartSpec(context.Background(), task, startSpecFor(task)); err != nil {
		t.Fatal(err)
	}
}

// endLostTaskGrace makes the hub's lost-task grace last until the returned func is
// called (then and after, every grace is over).
func endLostTaskGrace(th *testHub) func() {
	over := make(chan time.Time)
	th.h.lostTaskAfter = func(time.Duration) <-chan time.Time { return over }
	var once sync.Once
	return func() { once.Do(func() { close(over) }) }
}

func TestTasksMissingFromHelloAreReconciledAfterGrace(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	graceOver := endLostTaskGrace(th)

	// The worker row must exist before tasks can reference it.
	first := th.connectWorker(t, testWorkerInfo("w-1", "box"), nil, "w-1")
	first.close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th.h.IsWorkerConnected("w-1") })

	seedRunningTask(t, th, "t-lost", "w-1", protocol.OrphanPolicyFail)
	seedRunningTask(t, th, "t-outbox", "w-1", protocol.OrphanPolicyFail)
	seedRunningTask(t, th, "t-requeue", "w-1", protocol.OrphanPolicyRequeue)
	seedRunningTask(t, th, "t-listed", "w-1", protocol.OrphanPolicyFail)

	fw := th.connectWorker(t, testWorkerInfo("w-1", "box"),
		[]protocol.ActiveTaskInfo{{TaskID: "t-listed", Status: protocol.TaskStatusRunning}}, "w-1")

	// Within the grace window the worker's outbox delivers the final status of one task,
	// and nothing else is touched...
	zero := 0
	fw.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: "t-outbox", Status: protocol.TaskStatusCompleted, ExitCode: &zero})
	waitFor(t, 10*time.Second, "the outbox status", func() bool {
		return mustTask(t, th.st, "t-outbox").Status == protocol.TaskStatusCompleted
	})
	if got := mustTask(t, th.st, "t-lost"); got.Status != protocol.TaskStatusRunning {
		t.Fatalf("task reconciled before the grace period: %s", got.Status)
	}

	// ...then the grace ends.
	graceOver()
	waitFor(t, 10*time.Second, "lost task to fail", func() bool {
		return mustTask(t, th.st, "t-lost").Status == protocol.TaskStatusFailed
	})
	if got := mustTask(t, th.st, "t-lost"); got.ExitCode == nil || *got.ExitCode != -1 {
		t.Fatalf("lost task should fail with exit -1: %+v", got)
	}
	if got := mustTask(t, th.st, "t-outbox"); got.Status != protocol.TaskStatusCompleted {
		t.Fatalf("outbox-delivered status was overwritten: %s", got.Status)
	}
	if got := mustTask(t, th.st, "t-listed"); got.Status != protocol.TaskStatusRunning {
		t.Fatalf("task listed in hello must stay running: %s", got.Status)
	}
	// The requeue-policy task returns to the queue and is re-dispatched to the
	// connected worker.
	env := fw.expect(protocol.MsgTaskStart, 3*time.Second)
	if p, _ := protocol.DecodePayload[protocol.TaskStartPayload](env); p.TaskID != "t-requeue" {
		t.Fatalf("expected t-requeue to be re-dispatched, got %s", p.TaskID)
	}
}

func TestTasksVanishingFromHeartbeatAreReconciledAfterGrace(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	graceOver := endLostTaskGrace(th)

	first := th.connectWorker(t, testWorkerInfo("w-1", "box"), nil, "w-1")
	first.close()
	waitFor(t, 3*time.Second, "disconnect", func() bool { return !th.h.IsWorkerConnected("w-1") })
	seedRunningTask(t, th, "t-gone", "w-1", protocol.OrphanPolicyFail)
	seedRunningTask(t, th, "t-blip", "w-1", protocol.OrphanPolicyFail)

	fw := th.connectWorker(t, testWorkerInfo("w-1", "box"), []protocol.ActiveTaskInfo{
		{TaskID: "t-gone", Status: protocol.TaskStatusRunning},
		{TaskID: "t-blip", Status: protocol.TaskStatusRunning},
	}, "w-1")

	// Both drop off, then t-blip reappears within the grace window.
	fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{ActiveTaskIDs: []string{}})
	fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{ActiveTaskIDs: []string{"t-blip"}})
	waitFor(t, 10*time.Second, "both heartbeats handled", func() bool {
		th.h.mu.RLock()
		wc := th.h.workers["w-1"]
		th.h.mu.RUnlock()
		if wc == nil {
			return false
		}
		wc.mu.Lock()
		defer wc.mu.Unlock()
		return wc.activeTasks["t-blip"] && !wc.activeTasks["t-gone"]
	})
	graceOver()

	waitFor(t, 10*time.Second, "vanished task to fail", func() bool {
		return mustTask(t, th.st, "t-gone").Status == protocol.TaskStatusFailed
	})
	time.Sleep(100 * time.Millisecond)
	if got := mustTask(t, th.st, "t-blip"); got.Status != protocol.TaskStatusRunning {
		t.Fatalf("task that reappeared within the grace period was reconciled: %s", got.Status)
	}
}
