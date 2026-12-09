package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// directIssueHarness is a hub with one fake worker and a project, for direct sessions
// on issues (SYR-80X5C).
type directIssueHarness struct {
	cs    *chatServer
	fw    *fakeWorker
	proj  store.Project
	repos []store.Repo
}

func newDirectIssueHarness(t *testing.T) *directIssueHarness {
	t.Helper()
	cs := newChatServer(t)
	fw := cs.connectWorker(t, testWorkerInfo("w-1", "one"), nil, "w-1")
	proj, repos := newTaskProject(t, cs.st)
	return &directIssueHarness{cs: cs, fw: fw, proj: proj, repos: repos}
}

// start starts a direct terminal session from the New session dialog: on a new task
// when title is set, else on issueID.
func (d *directIssueHarness) start(t *testing.T, title, issueID string) fleetapi.DispatchResult {
	t.Helper()
	body := map[string]any{
		"worker_selector": map[string]any{"worker_id": "w-1"},
		"project_id":      d.proj.ID,
		"repo_id":         d.repos[0].ID,
		"session_kind":    "terminal",
		"agent":           "shell",
		"repo_path":       "/work/syre",
		"mode":            "interactive",
		"origin":          "direct",
	}
	if title != "" {
		body["new_task"] = map[string]any{"title": title}
	} else {
		body["issue_id"] = issueID
	}
	code, raw := d.cs.api(t, http.MethodPost, "/api/tasks", body)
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
	return res
}

// end reports the session's end from the worker, as syred does when its process exits,
// and waits until the hub has handled it (issue included: waiters wake after that).
func (d *directIssueHarness) end(t *testing.T, taskID string, status protocol.TaskStatus, exit int, git *protocol.GitSummary) {
	t.Helper()
	done, cancel := d.cs.h.WaitForTask(taskID)
	defer cancel()
	d.fw.send(protocol.MsgTaskStatus, protocol.TaskStatusPayload{TaskID: taskID, Status: status, ExitCode: &exit, GitSummary: git})
	select {
	case got := <-done:
		if got.Status != status {
			t.Fatalf("task ended %s, want %s", got.Status, status)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("task %s: no %s within 5s", taskID, status)
	}
}

func (d *directIssueHarness) issue(t *testing.T, id string) store.Issue {
	t.Helper()
	tk, err := d.cs.st.GetIssue(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func (d *directIssueHarness) wantStatus(t *testing.T, id string, want store.IssueStatus) store.Issue {
	t.Helper()
	tk := d.issue(t, id)
	if tk.Status != want {
		t.Fatalf("issue %s is %s, want %s", tk.SID, tk.Status, want)
	}
	return tk
}

// lastComment is the newest comment on the issue ("" when none).
func (d *directIssueHarness) lastComment(t *testing.T, id string) string {
	t.Helper()
	cms, err := d.cs.st.ListIssueComments(context.Background(), id)
	if err != nil || len(cms) == 0 {
		return ""
	}
	return cms[len(cms)-1].Body
}

var someChanges = &protocol.GitSummary{Commits: []string{"abc123 Speed up the board"}, DiffStat: "2 files changed, 10 insertions(+)"}

func TestDirectIssueSessionWithChangesMovesToReview(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	res := d.start(t, "Speed up the board load", "")
	d.wantStatus(t, res.IssueID, store.IssueStatusRunning)
	if from := mustTask(t, d.cs.st, res.TaskID).IssueFrom; from != store.IssueStatusBacklog {
		t.Fatalf("task issue_from = %q, want backlog", from)
	}

	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, res.IssueID, store.IssueStatusReview)
	if c := d.lastComment(t, res.IssueID); !strings.Contains(c, "with changes to review") || !strings.Contains(c, "moved to review") {
		t.Fatalf("comment %q: want it to say why", c)
	}
}

func TestDirectIssueSessionWithoutChangesGoesBackToBacklog(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	res := d.start(t, "Look into the flaky test", "")

	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, &protocol.GitSummary{BaseSHA: "a", HeadSHA: "a"})
	d.wantStatus(t, res.IssueID, store.IssueStatusBacklog)
	if c := d.lastComment(t, res.IssueID); !strings.Contains(c, "without changes") || !strings.Contains(c, "moved to backlog") {
		t.Fatalf("comment %q: want it to say why", c)
	}
}

// An interactive session's exit code is no verdict on the issue: never failed, but
// needs you so it shows.
func TestDirectIssueSessionFailedWithoutChangesAwaitingDecision(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	res := d.start(t, "Try the thing", "")

	d.end(t, res.TaskID, protocol.TaskStatusFailed, 2, nil)
	d.wantStatus(t, res.IssueID, store.IssueStatusAwaitingDecision)
	if c := d.lastComment(t, res.IssueID); !strings.Contains(c, "failed (exit 2)") || !strings.Contains(c, "moved to awaiting_decision") {
		t.Fatalf("comment %q: want it to say how it ended", c)
	}
}

// Changes are reviewed however the session ended.
func TestDirectIssueSessionFailedWithChangesMovesToReview(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	res := d.start(t, "Try the thing", "")
	d.end(t, res.TaskID, protocol.TaskStatusFailed, 1, &protocol.GitSummary{DirtyFiles: []string{"main.go"}})
	d.wantStatus(t, res.IssueID, store.IssueStatusReview)
}

func TestDirectIssueSessionCanceledGoesBackWhereItCameFrom(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	ctx := context.Background()

	// A new task: back to the backlog.
	res := d.start(t, "Never mind", "")
	d.end(t, res.TaskID, protocol.TaskStatusCanceled, -1, nil)
	d.wantStatus(t, res.IssueID, store.IssueStatusBacklog)
	if c := d.lastComment(t, res.IssueID); !strings.Contains(c, "was stopped") {
		t.Fatalf("comment %q: want it to say the session was stopped", c)
	}

	// An existing ready issue: running while the session lasts, then ready again.
	tk, err := d.cs.st.CreateIssue(ctx, store.Issue{ProjectID: d.proj.ID, Kind: store.IssueKindFeature, Title: "Ready one", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	res = d.start(t, "", tk.ID)
	d.wantStatus(t, tk.ID, store.IssueStatusRunning)
	d.end(t, res.TaskID, protocol.TaskStatusCanceled, -1, nil)
	d.wantStatus(t, tk.ID, store.IssueStatusReady)
}

// Reopening an issue in review: running again while the new session lasts, back to
// review when it ends, with or without new changes.
func TestDirectIssueSessionReopenedFromReview(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	first := d.start(t, "Speed up the board load", "")
	d.end(t, first.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, first.IssueID, store.IssueStatusReview)

	again := d.start(t, "", first.IssueID)
	d.wantStatus(t, first.IssueID, store.IssueStatusRunning)
	if from := mustTask(t, d.cs.st, again.TaskID).IssueFrom; from != store.IssueStatusReview {
		t.Fatalf("task issue_from = %q, want review", from)
	}
	d.end(t, again.TaskID, protocol.TaskStatusCompleted, 0, nil)
	d.wantStatus(t, first.IssueID, store.IssueStatusReview)
}

// Two sessions on one issue: the issue moves when the last one ends, and the changes
// of either count.
func TestDirectIssueSessionWaitsForTheLastSession(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	first := d.start(t, "Pair on it", "")
	second := d.start(t, "", first.IssueID) // already running: joins, remembers nothing
	if from := mustTask(t, d.cs.st, second.TaskID).IssueFrom; from != "" {
		t.Fatalf("joining session issue_from = %q, want empty", from)
	}

	d.end(t, second.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, first.IssueID, store.IssueStatusRunning)
	d.end(t, first.TaskID, protocol.TaskStatusCompleted, 0, nil)
	d.wantStatus(t, first.IssueID, store.IssueStatusReview)
}

// What the user or autopilot did meanwhile wins: an issue moved off running, or one that
// holds a lease, is left alone.
func TestDirectIssueSessionLeavesMovedOrLeasedIssues(t *testing.T) {
	t.Parallel()
	d := newDirectIssueHarness(t)
	ctx := context.Background()

	res := d.start(t, "Done by hand", "")
	tk := d.issue(t, res.IssueID)
	tk.Status = store.IssueStatusDone
	if _, err := d.cs.st.UpdateIssue(ctx, tk); err != nil {
		t.Fatal(err)
	}
	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	d.wantStatus(t, res.IssueID, store.IssueStatusDone)

	leased, err := d.cs.st.CreateIssue(ctx, store.Issue{ProjectID: d.proj.ID, Kind: store.IssueKindFeature, Title: "Autopilot's", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: leased.ID, RepoID: d.repos[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.cs.st.ClaimIssue(ctx, leased.ID, "w-1", "t-autopilot", time.Now(), time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	res = d.start(t, "", leased.ID)
	d.wantStatus(t, leased.ID, store.IssueStatusRunning) // the claim's, not the session's
	if from := mustTask(t, d.cs.st, res.TaskID).IssueFrom; from != "" {
		t.Fatalf("session on a leased issue issue_from = %q, want empty", from)
	}
	d.end(t, res.TaskID, protocol.TaskStatusCompleted, 0, someChanges)
	tk = d.wantStatus(t, leased.ID, store.IssueStatusRunning)
	if tk.Lease == nil {
		t.Fatal("the lease was dropped")
	}
}
