package sqlite

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestListLatestEventsReturnsNewestOldestFirst(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.CreateTask(ctx, store.Task{ID: "t1", SID: "tlatest1", Agent: "claude", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if _, err := s.AppendEvent(ctx, store.TaskEvent{TaskID: "t1", Kind: "milestone", Message: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := s.ListLatestEvents(ctx, "t1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Message != "3" || evs[1].Message != "4" {
		t.Fatalf("latest = %+v, want 3 then 4", evs)
	}
}

func TestTaskQueuesSeePastTheNewestPage(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.EnsureWorker(ctx, store.Worker{ID: "w1", Name: "w1"}); err != nil {
		t.Fatal(err)
	}
	mk := func(id string, status protocol.TaskStatus, worker string, i int) {
		t.Helper()
		if err := s.CreateTask(ctx, store.Task{ID: id, SID: "s" + id, WorkerID: worker, Agent: "claude", Status: status, CreatedAt: base.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	mk("old-run", protocol.TaskStatusRunning, "w1", 0)
	for i := range 5 {
		mk("q"+strconv.Itoa(i), protocol.TaskStatusQueued, "", i+1)
		mk("done"+strconv.Itoa(i), protocol.TaskStatusCompleted, "w1", i+10)
	}
	q, err := s.ListOldestQueuedTasks(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 2 || q[0].ID != "q1" || q[1].ID != "q0" {
		t.Fatalf("oldest queued = %v, want q1, q0", taskIDs(q))
	}
	live, err := s.ListLiveWorkerTasks(ctx, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].ID != "old-run" {
		t.Fatalf("live on w1 = %v, want old-run", taskIDs(live))
	}
}

func taskIDs(ts []store.Task) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.ID)
	}
	return out
}

func TestLatestTaskEventsIsOnePerTask(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c"} {
		if err := s.CreateTask(ctx, store.Task{ID: id, SID: "s" + id, Agent: "claude", Status: protocol.TaskStatusRunning}); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"a", "b", "a", "b", "a"} {
		if _, err := s.AppendEvent(ctx, store.TaskEvent{TaskID: id, Kind: "milestone", Message: id + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LatestTaskEvents(ctx, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a"].Message != "a4" || got["b"].Message != "b3" {
		t.Fatalf("latest = %+v", got)
	}
}

func TestCountProjectSlotTasks(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, name := range []string{"A", "B"} {
		if err := s.CreateProject(ctx, store.Project{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	projs, _ := s.ListProjects(ctx)
	pid := map[string]string{}
	for _, p := range projs {
		pid[p.Name] = p.ID
	}
	n := 0
	mk := func(project string, status protocol.TaskStatus, mode, origin string) {
		t.Helper()
		n++
		id := "t" + strconv.Itoa(n)
		if err := s.CreateTask(ctx, store.Task{ID: id, SID: "s" + id, ProjectID: project, Agent: "claude", Status: status, Mode: mode, Origin: origin}); err != nil {
			t.Fatal(err)
		}
	}
	mk(pid["A"], protocol.TaskStatusRunning, "oneshot", protocol.TaskOriginOrchestrator)
	mk(pid["A"], protocol.TaskStatusIdle, "chat", protocol.TaskOriginOrchestrator)
	mk(pid["A"], protocol.TaskStatusRunning, "chat", protocol.TaskOriginDirect)          // the user's own chat session
	mk(pid["A"], protocol.TaskStatusRunning, "interactive", protocol.TaskOriginExternal) // observed
	mk(pid["A"], protocol.TaskStatusCompleted, "oneshot", protocol.TaskOriginOrchestrator)
	mk(pid["B"], protocol.TaskStatusAssigned, "oneshot", protocol.TaskOriginDirect)
	got, err := s.CountProjectSlotTasks(ctx, []protocol.TaskStatus{protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle})
	if err != nil {
		t.Fatal(err)
	}
	if got[pid["A"]] != 2 || got[pid["B"]] != 1 {
		t.Fatalf("counts = %v, want A:2 B:1", got)
	}
}
