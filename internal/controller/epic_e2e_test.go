package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/store"
)

// The D4 exit criterion for the epic consolidator (docs/design/epic-consolidator.md): an
// epic with children on two machines, integrated on the hub.
//
//   - Two children start together, one on each machine, from the default branch: one
//     writes a.txt and shared.txt, the other its own shared.txt. Whichever reaches review
//     first is merged
//     into the integration branch syre/epic/<sid> in the hub's shadow repo; the other
//     conflicts on shared.txt, which opens a conflict-resolution issue under the epic.
//   - A third child, on small, starts from the integration branch (fan-out): its checkout
//     has the first child's work. Its own work merges cleanly.
//   - The resolution issue's checkout starts on the integration branch with the
//     conflicting work merged in and the conflicts left; once it resolves them, its work
//     merges and the conflict is resolved.
//   - With every child in review, the integration branch is restored on a machine, its
//     gate runs, and the epic goes to review with one delivery task. A child's Approve
//     pushes nothing; the epic's Approve delivers everything to origin as one commit.
func TestEpicConsolidatorEndToEnd(t *testing.T) {
	cs := newChatServer(t)
	ctx := context.Background()
	rest := func(method, path string, body any, want int) []byte {
		t.Helper()
		code, raw := cs.api(t, method, path, body)
		if code != want {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return raw
	}
	origin := filepath.Join(t.TempDir(), "app.git")
	personGit(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(t.TempDir(), "seed")
	personGit(t, t.TempDir(), "clone", "-q", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	personGit(t, seed, "add", "-A")
	personGit(t, seed, "commit", "-q", "-m", "init")
	personGit(t, seed, "push", "-q", "origin", "HEAD:main")
	base := personGit(t, seed, "rev-parse", "HEAD")

	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Epics", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	proj, err := cs.h.resolveProject(ctx, "Epics")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: origin, DefaultBranch: "main",
		DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repoID := repos[0].ID
	cs.h.admission.paceWindow = 100 * time.Millisecond // three runs on two machines in a test's time
	rootSmall, rootBig := t.TempDir(), t.TempDir()
	startSnapshotDaemon(t, cs, "small", rootSmall, t.TempDir())
	startSnapshotDaemon(t, cs, "big", rootBig, t.TempDir())

	ep, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Checkout revamp", Status: store.IssueStatusReady,
		VerifyCmd: "git status"})
	if err != nil {
		t.Fatal(err)
	}
	child := func(title, body, machine string) store.Issue {
		t.Helper()
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, ParentID: ep.ID, Kind: store.IssueKindFeature, Title: title, Body: body,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: machine}})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	view := func() epic.View {
		var v epic.View
		if err := json.Unmarshal(rest(http.MethodGet, "/api/epics/"+ep.SID+"/integration", nil, http.StatusOK), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	mergeOf := func(v epic.View, issueID string) epic.Merge {
		for _, m := range v.Merges {
			if m.IssueID == issueID {
				return m
			}
		}
		return epic.Merge{}
	}

	// Two children, one on each machine, both from the default branch.
	one := child("Add a", "mock_write a.txt from one\nmock_write shared.txt one", "small")
	three := child("Change shared", "mock_write shared.txt three", "big")
	cs.h.kickScheduler()
	var v epic.View
	var first, conflicted store.Issue
	waitFor(t, 90*time.Second, "one child merged and the other in conflict", func() bool {
		v = view()
		m1, m3 := mergeOf(v, one.ID), mergeOf(v, three.ID)
		switch {
		case m1.State == epic.MergeMerged && m3.State == epic.MergeConflict:
			first, conflicted = one, three
		case m3.State == epic.MergeMerged && m1.State == epic.MergeConflict:
			first, conflicted = three, one
		default:
			return false
		}
		return true
	})
	if len(v.Repos) != 1 || v.Repos[0].Name != "syre/epic/"+ep.SID || v.Repos[0].Base != base || v.Branch != "syre/epic/"+ep.SID {
		t.Fatalf("integration branch %+v", v.Repos)
	}
	conflict := mergeOf(v, conflicted.ID)
	if !slices.Equal(conflict.Files, []string{"shared.txt"}) || conflict.Resolution == "" {
		t.Fatalf("conflict %+v", conflict)
	}
	fix, err := cs.st.GetIssue(ctx, conflict.Resolution)
	if err != nil || fix.ParentID != ep.ID || !strings.Contains(fix.Body, "shared.txt") || !strings.Contains(fix.Body, "the conflicts left in") {
		t.Fatalf("resolution issue %+v %v", fix, err)
	}
	// The integration branch lives in the hub's shadow repo, not in origin.
	shadow, err := cs.h.mods.githost.ShadowPath(repoID)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitutil.BranchTip(ctx, shadow, "syre/epic/"+ep.SID); got != v.Repos[0].Tip {
		t.Fatalf("shadow branch at %q, view says %q", got, v.Repos[0].Tip)
	}
	if out := personGit(t, origin, "for-each-ref", "refs/heads/"); strings.Contains(out, "syre/") {
		t.Fatalf("origin got a branch:\n%s", out)
	}

	// Fan-out: a third child, on small, starts from the integration branch.
	tipAtStart := v.Repos[0].Tip
	two := child("Add b", "mock_write b.txt from two", "small")
	cs.h.kickScheduler()
	var twoTask store.Task
	waitForState(t, 90*time.Second, "the third child merged", func() bool {
		v = view()
		tasks, _ := cs.st.ListTasksByIssue(ctx, two.ID)
		if len(tasks) > 0 {
			twoTask = tasks[0]
		}
		return mergeOf(v, two.ID).State == epic.MergeMerged
	}, func() string { return epicState(t, cs, ep.ID) })
	if twoTask.WorkerID != "small" || len(twoTask.Worktrees) != 1 || twoTask.Worktrees[0].BaseSHA != tipAtStart {
		t.Fatalf("the third child %+v (integration tip %s)", twoTask.Worktrees, tipAtStart)
	}
	firstFile := map[string]string{one.ID: "a.txt", three.ID: "shared.txt"}[first.ID]
	if _, err := os.Stat(filepath.Join(twoTask.Worktrees[0].WorktreePath, firstFile)); err != nil {
		t.Fatalf("the third child does not start with %s's work: %v", first.SID, err)
	}

	// The resolution issue resolves the conflict, and with every child in review the
	// epic's gate passes and the epic waits in review for its one delivery.
	cs.h.kickScheduler()
	waitFor(t, 120*time.Second, "the conflict resolved and the epic in review", func() bool {
		v = view()
		cur, _ := cs.st.GetIssue(ctx, ep.ID)
		return mergeOf(v, conflicted.ID).State == epic.MergeResolved && mergeOf(v, fix.ID).State == epic.MergeMerged &&
			v.Final != nil && v.Final.State == epic.FinalReview && cur.Status == store.IssueStatusReview
	})
	tip := v.Repos[0].Tip
	for _, f := range []string{"a.txt", "b.txt", "shared.txt"} {
		if _, found, err := gitutil.ShowFile(ctx, shadow, tip, f); err != nil || !found {
			t.Fatalf("the integration branch lacks %s: %v", f, err)
		}
	}
	sharedRaw, _, _ := gitutil.ShowFile(ctx, shadow, tip, "shared.txt")
	shared := string(sharedRaw)
	if strings.Contains(shared, "<<<<<<<") || !strings.Contains(shared, "one") || !strings.Contains(shared, "three") {
		var said []string
		if chats, _ := cs.st.ListChatSessionsByIssue(ctx, fix.ID); len(chats) > 0 {
			evs, _ := cs.st.ListChatEvents(ctx, chats[0].ID, 0, 500)
			for _, e := range evs {
				if strings.Contains(e.JSON, `"kind":"message"`) {
					said = append(said, e.JSON)
				}
			}
		}
		t.Fatalf("shared.txt on the integration branch:\n%s\nthe resolution's agent said: %v", shared, said)
	}

	// A child's Approve pushes nothing: its work lands with the epic.
	twoTasks, _ := cs.st.ListTasksByIssue(ctx, two.ID)
	rest(http.MethodPost, "/api/tasks/"+twoTasks[0].SID+"/review", map[string]any{"decision": "approved"}, http.StatusOK)
	if got := personGit(t, origin, "rev-parse", "main"); got != base {
		t.Fatalf("a child's Approve moved origin main to %s", got)
	}
	// The epic's Approve delivers the integration branch once.
	deliveryTask, err := cs.st.GetTask(ctx, v.Final.TaskID)
	if err != nil || deliveryTask.IssueID != ep.ID {
		t.Fatalf("delivery task %+v %v", deliveryTask, err)
	}
	// The delivery commits as the machine (a CI runner has no git identity).
	worktree := deliveryTask.Worktrees[0].WorktreePath
	if branch := personGit(t, worktree, "symbolic-ref", "--short", "HEAD"); branch != "syre/epic/"+ep.SID || personGit(t, worktree, "rev-parse", "HEAD") != tip {
		t.Fatalf("the delivery checkout is on %s, not the integration branch's tip", branch)
	}
	personGit(t, worktree, "config", "user.name", "Machine")
	personGit(t, worktree, "config", "user.email", "machine@example.com")
	var approved struct {
		Review map[string]any `json:"review"`
	}
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+deliveryTask.SID+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &approved)
	if approved.Review["delivery_status"] != store.DeliveryStatusDelivered {
		t.Fatalf("epic delivery %+v", approved.Review)
	}
	if n := personGit(t, origin, "rev-list", "--count", base+"..main"); n != "1" {
		t.Fatalf("origin main has %s commits past the base, want one delivery", n)
	}
	check := filepath.Join(t.TempDir(), "check")
	personGit(t, t.TempDir(), "clone", "-q", origin, check)
	for _, f := range []string{"a.txt", "b.txt", "shared.txt"} {
		if _, err := os.Stat(filepath.Join(check, f)); err != nil {
			t.Fatalf("origin main lacks %s: %v", f, err)
		}
	}
}

// epicState describes an epic's children and their runs, for a test that timed out.
func epicState(t *testing.T, cs *chatServer, epicID string) string {
	t.Helper()
	ctx := context.Background()
	kids, _ := cs.st.ListIssues(ctx, store.IssueFilter{ParentID: epicID})
	var b strings.Builder
	if ep, err := cs.st.GetIssue(ctx, epicID); err == nil {
		p, _ := cs.st.GetProject(ctx, ep.ProjectID)
		b.WriteString(fmt.Sprintf("project autopilot %v; ", p.Autopilot))
	}
	ready, err := cs.st.ListDispatchableIssues(ctx, "", 200)
	b.WriteString(fmt.Sprintf("dispatchable %d %v", len(ready), err))
	for _, k := range kids {
		b.WriteString("\n" + k.SID + " " + k.Title + ": " + k.Status)
		if k.Status == store.IssueStatusReady {
			cs.h.waiting.mu.Lock()
			b.WriteString("\n  waiting: " + cs.h.waiting.last["issue:"+k.ID])
			cs.h.waiting.mu.Unlock()
		}
		tasks, _ := cs.st.ListTasksByIssue(ctx, k.ID)
		for _, tk := range tasks {
			b.WriteString("\n  task " + tk.SID + " on " + tk.WorkerID + ": " + tk.Status + " " + tk.Summary)
		}
		chats, _ := cs.st.ListChatSessionsByIssue(ctx, k.ID)
		for _, c := range chats {
			b.WriteString("\n  chat " + c.SID + ": " + string(c.Status) + " " + c.LastErrorJSON)
		}
	}
	return b.String()
}
