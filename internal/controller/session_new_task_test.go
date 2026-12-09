package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/store"
)

func newTaskProject(t *testing.T, st store.Store) (store.Project, []store.Repo) {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: "Syre"}); err != nil {
		t.Fatal(err)
	}
	projs, _ := st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	for _, name := range []string{"syre", "syre-web"} {
		if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: name, RemoteURL: "https://github.com/acme/" + name + ".git", DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	repos, _ := st.ListRepos(ctx, proj.ID)
	return proj, repos
}

// "New task" in the New session dialog: the hub creates the issue in the project with
// the chosen repo bindings, then dispatches the session on it (SYR-177GB).
func TestSessionNewTaskCreatesIssueWithBindingsAndDispatchesOnIt(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	ctx := context.Background()
	proj, repos := newTaskProject(t, cs.st)

	code, raw := cs.api(t, http.MethodPost, "/api/tasks", map[string]any{
		"worker_selector": map[string]any{"worker_id": "w-1"},
		"project_id":      proj.ID,
		"repo_id":         repos[1].ID,
		"session_kind":    "terminal",
		"agent":           "shell",
		"repo_path":       "/work/syre-web",
		"branch":          "bug/fix-the-flaky-proctree-test",
		"use_checkout":    true,
		"mode":            "interactive",
		"origin":          "direct",
		"new_task":        map[string]any{"title": "  Fix the flaky proctree test ", "repo_ids": []string{repos[1].ID, repos[0].Name}},
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /api/tasks: %d %s", code, raw)
	}
	var res fleetapi.DispatchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.IssueID == "" {
		t.Fatalf("dispatch result has no issue: %s", raw)
	}
	tk, err := cs.st.GetIssue(ctx, res.IssueID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Title != "Fix the flaky proctree test" || tk.ProjectID != proj.ID || tk.Kind != store.IssueKindBug || tk.Status != store.IssueStatusRunning {
		t.Fatalf("issue %+v: want the task line, in the project, a bug (from the branch), running", tk)
	}
	bindings, _ := cs.st.ListIssueRepoBindings(ctx, tk.ID)
	got := map[string]string{}
	for _, b := range bindings {
		got[b.RepoID] = b.TargetBranch
	}
	if len(got) != 2 || got[repos[1].ID] != "bug/fix-the-flaky-proctree-test" || got[repos[0].ID] != "" {
		t.Fatalf("bindings %+v: want both repos, the session's on its branch", bindings)
	}
	task := mustTask(t, cs.st, res.TaskID)
	if task.IssueID != tk.ID || task.RepoID != repos[1].ID || task.Branch != "bug/fix-the-flaky-proctree-test" || task.ProjectID != proj.ID {
		t.Fatalf("task %+v: want it on the new issue, repo and branch", task)
	}
	if !strings.Contains(task.WorkKey, tk.ID) && !strings.Contains(task.WorkKey, strings.ToLower(tk.SID)) && !strings.Contains(task.WorkKey, tk.SID) {
		t.Fatalf("work key %q doesn't name the issue %s", task.WorkKey, tk.SID)
	}
}

// A dispatch that fails after the issue was created keeps the issue and says so.
func TestSessionNewTaskDispatchFailureKeepsIssue(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	ctx := context.Background()
	proj, repos := newTaskProject(t, cs.st)

	code, raw := cs.api(t, http.MethodPost, "/api/tasks", map[string]any{
		"worker_selector": map[string]any{"worker_id": "w-1"},
		"project_id":      proj.ID,
		"repo_id":         repos[0].ID,
		"session_kind":    "terminal",
		"agent":           "shell",
		"repo_path":       "/work/syre",
		"kind":            "not a kind!", // DispatchTask refuses it after the issue exists
		"origin":          "direct",
		"new_task":        map[string]any{"title": "Try the thing"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("POST /api/tasks: %d %s, want 400", code, raw)
	}
	var out struct {
		Error    string `json:"error"`
		IssueID  string `json:"issue_id"`
		IssueSID string `json:"issue_sid"`
	}
	_ = json.Unmarshal(raw, &out)
	if out.IssueID == "" || out.IssueSID == "" || !strings.Contains(out.Error, "created "+strings.ToUpper(out.IssueSID)+"-") || !strings.Contains(out.Error, "didn't start") {
		t.Fatalf("error %+v: want it to name the created issue", out)
	}
	tk, err := cs.st.GetIssue(ctx, out.IssueID)
	if err != nil || tk.Title != "Try the thing" || tk.Kind != store.IssueKindFeature || tk.Status != store.IssueStatusBacklog {
		t.Fatalf("issue %+v (%v): want it kept, a feature, in the backlog", tk, err)
	}
	if b, _ := cs.st.ListIssueRepoBindings(ctx, tk.ID); len(b) != 1 || b[0].RepoID != repos[0].ID {
		t.Fatalf("bindings %+v: want the session's repo", b)
	}
	if tasks, _ := cs.st.ListTasks(ctx, "", "", 10); len(tasks) != 0 {
		t.Fatalf("tasks %+v: want none", tasks)
	}
}

// A new task needs a project, and a validation failure creates nothing.
func TestSessionNewTaskNeedsProject(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	code, raw := cs.api(t, http.MethodPost, "/api/tasks", map[string]any{
		"session_kind": "terminal", "agent": "shell", "repo_path": "~", "origin": "direct",
		"new_task": map[string]any{"title": "Orphan"},
	})
	if code != http.StatusBadRequest || !strings.Contains(string(raw), "needs a project") {
		t.Fatalf("POST /api/tasks: %d %s, want 400 needs a project", code, raw)
	}
	if tks, _ := cs.st.ListIssues(ctx, store.IssueFilter{}); len(tks) != 0 {
		t.Fatalf("issues %+v: want none", tks)
	}
}

func TestKindFromBranch(t *testing.T) {
	t.Parallel()
	for branch, want := range map[string]store.IssueKind{
		"":                       store.IssueKindFeature,
		"fix-the-flaky-test":     store.IssueKindFeature,
		"feat/syr-1-x":           store.IssueKindFeature,
		"bug/syr-1-x":            store.IssueKindBug,
		"fix/x":                  store.IssueKindBug,
		"chore/bump-deps":        store.IssueKindChore,
		"Spike/try-it":           store.IssueKindSpike,
		"someone/personal-thing": store.IssueKindFeature,
	} {
		if got := kindFromBranch(branch); got != want {
			t.Errorf("kindFromBranch(%q) = %q, want %q", branch, got, want)
		}
	}
}
