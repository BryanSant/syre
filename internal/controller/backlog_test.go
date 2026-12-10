package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The backlog's ad-hoc tasks are queried as such: they used to be cut from the newest
// tasks of any kind, so newer issue runs pushed every ad-hoc task out.
func TestBacklogListsAdHocTasksBehindNewerIssueRuns(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Busy", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	if err := th.st.CreateTask(ctx, store.Task{ID: "adhoc", WorkerID: "w1", Agent: "mock", Workdir: "/src", Prompt: "one-off", Status: protocol.TaskStatusRunning, CreatedAt: base}); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := th.st.CreateTask(ctx, store.Task{ID: fmt.Sprintf("run-%d", i), IssueID: tk.ID, WorkerID: "w1", Agent: "mock", Workdir: "/src", Prompt: "go", Status: protocol.TaskStatusRunning, CreatedAt: base.Add(time.Duration(i+1) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := th.svc.Backlog(ctx, fleetapi.BacklogInput{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tasks) != 1 || res.Tasks[0].ID != "adhoc" || res.Tasks[0].Title != "one-off" {
		t.Fatalf("backlog tasks = %+v, want the ad-hoc task", res.Tasks)
	}
}

// The backlog's issue status filters its issues and its task status its ad-hoc tasks.
func TestBacklogFiltersIssuesAndTasksByTheirOwnStatus(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	for _, st := range []store.IssueStatus{store.IssueStatusReady, store.IssueStatusDone} {
		if _, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: string(st), Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []protocol.TaskStatus{protocol.TaskStatusRunning, protocol.TaskStatusQueued} {
		if err := th.st.CreateTask(ctx, store.Task{ID: string(st), WorkerID: "w1", Agent: "mock", Workdir: "/src", Prompt: "go", Status: st}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := th.svc.Backlog(ctx, fleetapi.BacklogInput{IssueStatus: store.IssueStatusDone, TaskStatus: protocol.TaskStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Issues) != 1 || res.Issues[0].Status != store.IssueStatusDone || len(res.Tasks) != 1 || res.Tasks[0].ID != "queued" {
		t.Fatalf("backlog = issues %+v tasks %+v, want the done issue and the queued task", res.Issues, res.Tasks)
	}
	res, err = th.svc.Backlog(ctx, fleetapi.BacklogInput{IssueStatus: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Issues) != 1 || res.Issues[0].Status != store.IssueStatusReady || len(res.Tasks) != 2 {
		t.Fatalf("backlog = issues %+v tasks %+v, want the ready issue and every task", res.Issues, res.Tasks)
	}
}
