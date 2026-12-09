package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// leasedIssue is an issue the scheduler leased to task taskID on machine w1.
func leasedIssue(t *testing.T, th *testHub, taskID string) store.Issue {
	t.Helper()
	ctx := context.Background()
	repo := store.Repo{ID: "repo-" + taskID, ProjectIDs: []string{store.DefaultProjectID}, Name: "demo-" + taskID, RemoteURL: "https://example.com/" + taskID + ".git"}
	if err := th.st.CreateRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Leased " + taskID, Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.st.GetWorker(ctx, "w1"); err != nil {
		upsertBox(t, th.st, "w1", "box")
	}
	if err := th.st.CreateTask(ctx, store.Task{ID: taskID, IssueID: tk.ID, WorkerID: "w1", Agent: "mock", Workdir: "/src", Prompt: "go", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := th.st.ClaimIssue(ctx, tk.ID, "w1", taskID, time.Now().UTC(), time.Hour)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return claimed
}

func issueErrCode(err error) IssueErrorCode {
	var ie *IssueError
	if errors.As(err, &ie) {
		return ie.Code
	}
	return ""
}

// An agent that does not hold an issue's fleet lease may not move it: it used to clear
// the lease and let the scheduler start a second run on the same branch.
func TestIssueTransitionRefusesAnotherCallersFleetLease(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	tk := leasedIssue(t, th, "task-a")

	_, err := th.h.IssueTransition(ctx, IssueCaller{Actor: "agent/other", SessionID: "s2"}, IssueTransitionIn{ID: tk.ID, Status: store.IssueStatusReady})
	if code := issueErrCode(err); code != ErrCodeNotYourClaim {
		t.Fatalf("transition by a non-holder: err = %v, want %s", err, ErrCodeNotYourClaim)
	}
	got, _ := th.st.GetIssue(ctx, tk.ID)
	if got.Status != store.IssueStatusRunning || got.Lease == nil || got.Lease.TaskID != "task-a" {
		t.Fatalf("the lease was disturbed: status=%s lease=%+v", got.Status, got.Lease)
	}
}

// Every surface that moves a leased issue out of its run ends the run: the lease goes
// and the run's task is canceled (manage_work used to leave the lease in place, and
// issue_transition left the task running).
func TestMovingALeasedIssueEndsItsRun(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()

	cases := []struct {
		name string
		move func(tk store.Issue) error
	}{
		{"issue_transition by an operator", func(tk store.Issue) error {
			_, err := th.h.IssueTransition(ctx, IssueCaller{Actor: "user/op", IsOperator: true}, IssueTransitionIn{ID: tk.ID, Status: store.IssueStatusReady})
			return err
		}},
		{"manage_work update", func(tk store.Issue) error {
			_, err := th.svc.ManageWork(ctx, fleetapi.ManageWorkInput{Action: "update", Items: []fleetapi.WorkItemInput{{ID: tk.ID, Status: store.IssueStatusReady}}})
			return err
		}},
	}
	for i, c := range cases {
		taskID := "task-" + string(rune('m'+i))
		tk := leasedIssue(t, th, taskID)
		if err := c.move(tk); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, _ := th.st.GetIssue(ctx, tk.ID)
		if got.Status != store.IssueStatusReady || got.Lease != nil {
			t.Fatalf("%s: status=%s lease=%+v, want ready with no lease", c.name, got.Status, got.Lease)
		}
		task, _ := th.st.GetTask(ctx, taskID)
		if task.Status != protocol.TaskStatusCanceled {
			t.Fatalf("%s: the run's task is %s, want canceled", c.name, task.Status)
		}
	}
}

// The issue's own run closing its issue keeps running: it is the one answering.
func TestIssueTransitionByItsOwnRunKeepsTheRun(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	tk := leasedIssue(t, th, "task-own")

	run := IssueCaller{Actor: "T1", SessionID: "chat-1", ScopedIssueID: tk.ID}
	got, err := th.h.IssueTransition(ctx, run, IssueTransitionIn{ID: tk.ID, Status: store.IssueStatusDone, Summary: "shipped"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.IssueStatusDone || got.Lease != nil {
		t.Fatalf("status=%s lease=%+v, want done with no lease", got.Status, got.Lease)
	}
	if task, _ := th.st.GetTask(ctx, "task-own"); task.Status != protocol.TaskStatusRunning {
		t.Fatalf("the run's own task is %s, want still running", task.Status)
	}
	comments, _ := th.st.ListIssueComments(ctx, tk.ID)
	if len(comments) != 1 || comments[0].Kind != store.CommentKindResolution {
		t.Fatalf("resolution comment: %+v", comments)
	}
}

// A failed transition writes no resolution comment (it used to be written first).
func TestIssueTransitionRefusedWritesNoComment(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	tk := leasedIssue(t, th, "task-nc")
	_, err := th.h.IssueTransition(ctx, IssueCaller{Actor: "agent/other", SessionID: "s2"}, IssueTransitionIn{ID: tk.ID, Status: store.IssueStatusDone, Summary: "not mine"})
	if err == nil {
		t.Fatal("transition by a non-holder succeeded")
	}
	if comments, _ := th.st.ListIssueComments(ctx, tk.ID); len(comments) != 0 {
		t.Fatalf("a refused transition left comments: %+v", comments)
	}
}

// Anonymous callers all share one actor, so a matching actor does not let one of them
// release another session's claim.
func TestIssueReleaseRefusesAnotherAnonymousSession(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Claimed", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	holder := IssueCaller{SessionID: "sess-1"}
	if _, err := th.h.IssueClaim(ctx, holder, tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.IssueRelease(ctx, IssueCaller{SessionID: "sess-2"}, tk.ID, ""); issueErrCode(err) != ErrCodeNotYourClaim {
		t.Fatalf("release by another anonymous session: err = %v, want %s", err, ErrCodeNotYourClaim)
	}
	if _, err := th.h.IssueRelease(ctx, holder, tk.ID, ""); err != nil {
		t.Fatalf("release by the holder: %v", err)
	}
}

// A session's own MCP server names it; headers cannot make it someone else.
func TestScopedIssueBusIgnoresIdentityHeaders(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Syre-Actor", "user/admin")
	hdr.Set("X-Syre-Session", "someone-else")
	req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: hdr}}

	scoped := callerFromMCPRequest(req, IssueMCPOptions{DefaultActor: "T42", ScopedIssueID: "issue-1"})
	if scoped.Actor != "T42" || scoped.SessionID == "someone-else" {
		t.Fatalf("scoped caller = %+v, want actor T42 and no header session", scoped)
	}
	shared := callerFromMCPRequest(req, IssueMCPOptions{})
	if shared.Actor != "user/admin" || shared.SessionID != "someone-else" {
		t.Fatalf("shared endpoint caller = %+v, want the header identity", shared)
	}
}

// A managed session may only ask on its own issue, and issue refs it names must be in
// projects it may access.
func TestIssueBusScopesAskAndReferences(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	mine, _ := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Mine", Status: store.IssueStatusReady})
	other, _ := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Other", Status: store.IssueStatusReady})

	scoped := IssueCaller{Actor: "T1", ScopedIssueID: mine.ID}
	if _, err := th.h.IssueAsk(ctx, scoped, IssueAskIn{ID: other.ID, Question: "?"}); issueErrCode(err) != ErrCodeForbidden {
		t.Fatalf("ask on another issue: err = %v, want %s", err, ErrCodeForbidden)
	}

	if err := th.st.CreateProject(ctx, store.Project{ID: "proj-secret", Name: "Secret"}); err != nil {
		t.Fatal(err)
	}
	secret, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: "proj-secret", Kind: store.IssueKindFeature, Title: "Secret", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	limited := IssueCaller{Actor: "T2", AllowedProjects: []string{store.DefaultProjectID}}
	_, err = th.h.IssueUpdate(ctx, limited, []IssueUpdateItem{{ID: mine.ID, Add: &IssueUpdateListOps{BlockedBy: []string{secret.ID}}}})
	if issueErrCode(err) != ErrCodeForbidden {
		t.Fatalf("blocked_by in a forbidden project: err = %v, want %s", err, ErrCodeForbidden)
	}
	if edges, _ := th.st.ListIssueEdges(ctx, mine.ID); len(edges) != 0 {
		t.Fatalf("edges written for a refused update: %+v", edges)
	}
}

// A follow-up turn that cannot be sent (its machine is offline) leaves the finished work
// in review. It used to move the issue to running first, so the send's error failed or
// requeued the reviewed run.
func TestSendIssueTurnThatCannotBeSentLeavesReview(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Reviewed", Status: store.IssueStatusReview})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := th.st.CreateChatSession(ctx, store.ChatSession{
		ID: "chat-review", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "mock", IssueID: tk.ID,
		Status: protocol.ChatStatusIdle, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := th.h.SendIssueTurn(ctx, tk.ID, "tighten error handling"); err == nil {
		t.Fatal("SendIssueTurn to an offline machine succeeded")
	}
	got, _ := th.st.GetIssue(ctx, tk.ID)
	if got.Status != store.IssueStatusReview {
		t.Fatalf("issue is %s after an unsent follow-up, want review", got.Status)
	}
}

// Deleting a leased issue ends its run: it used to leave the task running and its chats
// open, working on an issue that no longer exists.
func TestDeletingALeasedIssueEndsItsRun(t *testing.T) {
	cs := newChatServer(t)
	ctx := context.Background()
	tk := leasedIssue(t, cs.testHub, "task-del")
	if code, body := cs.api(t, http.MethodDelete, "/api/issues/"+tk.ID, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	if _, err := cs.st.GetIssue(ctx, tk.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("issue after delete: %v", err)
	}
	if task, _ := cs.st.GetTask(ctx, "task-del"); task.Status != protocol.TaskStatusCanceled {
		t.Fatalf("the deleted issue's task is %s, want canceled", task.Status)
	}
}
