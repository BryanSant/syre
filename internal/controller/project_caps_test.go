package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func cappedProject(t *testing.T, st store.Store, name string, limit int) store.Project {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: name, MaxConcurrent: limit}); err != nil {
		t.Fatal(err)
	}
	projs, _ := st.ListProjects(ctx)
	for _, p := range projs {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("project %s not created", name)
	return store.Project{}
}

func TestProjectCapHoldsQueuedAndAutomaticWork(t *testing.T) {
	t.Parallel()
	cs, _ := scopeTestFleet(t)
	ctx := context.Background()
	capped := cappedProject(t, cs.st, "Capped", 1)
	free := cappedProject(t, cs.st, "Free", 0)

	// REST validates the cap.
	if code, _ := cs.api(t, http.MethodPatch, "/api/projects/"+capped.ID, map[string]any{"max_concurrent": -1}); code != http.StatusBadRequest {
		t.Fatalf("negative cap accepted: %d", code)
	}
	if code, raw := cs.api(t, http.MethodPatch, "/api/projects/"+capped.ID, map[string]any{"max_concurrent": 1}); code != http.StatusOK || decodeInto[store.Project](t, raw).MaxConcurrent != 1 {
		t.Fatalf("set cap: %d %s", code, raw)
	}

	// Each queued a millisecond after the last: the queue orders by creation time, and
	// tasks created within the clock's resolution would tie.
	queuedAt := time.Now().UTC()
	queue := func(id, project string) {
		t.Helper()
		queuedAt = queuedAt.Add(time.Millisecond)
		task := store.Task{ID: id, SID: "t" + id, ProjectID: project, Agent: "mock", Workdir: "/repo", Prompt: "p",
			Mode: protocol.TaskModeOneshot, Status: protocol.TaskStatusQueued, CreatedAt: queuedAt}
		if err := cs.st.CreateTaskWithStartSpec(ctx, task, startSpecFor(task)); err != nil {
			t.Fatal(err)
		}
	}
	queue("c-1", capped.ID)
	queue("c-2", capped.ID)
	queue("c-3", capped.ID)
	queue("f-1", free.ID)
	queue("f-2", free.ID)
	cs.h.SchedulePending(ctx)
	placed := func(ids ...string) int {
		n := 0
		for _, id := range ids {
			if mustTask(t, cs.st, id).Status != protocol.TaskStatusQueued {
				n++
			}
		}
		return n
	}
	if n := placed("c-1", "c-2", "c-3"); n != 1 {
		t.Fatalf("capped project placed %d, want 1", n)
	}
	if n := placed("f-1", "f-2"); n != 2 {
		t.Fatalf("uncapped project placed %d, want 2", n)
	}
	// Oldest first: c-1 runs, the others wait.
	if mustTask(t, cs.st, "c-1").Status == protocol.TaskStatusQueued {
		t.Fatal("the oldest task did not get the slot")
	}

	// The Orchestrator's dispatch waits too, saying why; the user's starts.
	mkChat(t, cs.st, "c-cmd", true)
	res, err := cs.svc.DispatchTask(orchestratorCtx("c-cmd"), fleetapi.DispatchRequest{ProjectID: capped.ID, Agent: "mock", RepoPath: "/repo", Prompt: "p"})
	if err != nil || res.WorkerID != "" || !strings.Contains(strings.Join(res.Warnings, " "), "project Capped is at its limit of 1 running at once") {
		t.Fatalf("automatic dispatch at cap: %+v %v", res, err)
	}
	if res, err := cs.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{ProjectID: capped.ID, Agent: "mock", RepoPath: "/repo", Prompt: "p"}); err != nil || res.WorkerID == "" {
		t.Fatalf("user dispatch at cap: %+v %v", res, err)
	}

	// Raising the cap lets the queue move.
	if code, _ := cs.api(t, http.MethodPatch, "/api/projects/"+capped.ID, map[string]any{"max_concurrent": 0}); code != http.StatusOK {
		t.Fatalf("clear cap: %d", code)
	}
	waitFor(t, 3*time.Second, "queued work placed after the cap was lifted", func() bool { return placed("c-1", "c-2", "c-3") == 3 })
}

func TestProjectCapHoldsIssueRuns(t *testing.T) {
	t.Parallel()
	cs, _ := scopeTestFleet(t)
	cs.markChatCapable(t)
	ctx := context.Background()
	proj := cappedProject(t, cs.st, "Issues", 1)
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://github.com/acme/api.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	var issues []store.Issue
	for i := 0; i < 3; i++ {
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "T", Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"}})
		if err != nil {
			t.Fatal(err)
		}
		_ = cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID, TargetBranch: "feat/x"})
		issues = append(issues, tk)
	}
	if _, err := cs.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	running := func() int {
		n := 0
		for _, tk := range issues {
			if cur, _ := cs.st.GetIssue(ctx, tk.ID); cur.Status == store.IssueStatusRunning {
				n++
			}
		}
		return n
	}
	waitFor(t, 3*time.Second, "one issue running", func() bool { return running() == 1 })
	// A pass claims what it starts before it returns.
	cs.h.SchedulePending(ctx)
	if n := running(); n != 1 {
		t.Fatalf("%d issues running, cap 1", n)
	}
}
