package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/store"
)

// Another issue of the project lands on main by Syre's own direct delivery while an epic
// is open: its MergeLanded brings main's new head into the epic's integration branch (the
// shadow repo lacks it; it is fetched from the child's machine, whose checkout fetches it
// from origin).
func TestEpicFollowsADeliveryIntoMain(t *testing.T) {
	t.Parallel()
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
	gittest.Run(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(t.TempDir(), "seed")
	gittest.Run(t, t.TempDir(), "clone", "-q", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "init")
	gittest.Run(t, seed, "push", "-q", "origin", "HEAD:main")

	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Follow", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	proj, err := cs.h.resolveProject(ctx, "Follow")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: origin, DefaultBranch: "main",
		DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repoID := repos[0].ID
	root := t.TempDir()
	startSnapshotDaemon(t, cs, "box", root, t.TempDir())

	ep, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Revamp", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	issue := func(parent, title, body, machine string, bind bool) store.Issue {
		t.Helper()
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, ParentID: parent, Kind: store.IssueKindFeature, Title: title, Body: body,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock", Machine: machine}})
		if err != nil {
			t.Fatal(err)
		}
		if bind {
			if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoID}); err != nil {
				t.Fatal(err)
			}
		}
		return tk
	}
	child := issue(ep.ID, "Child", "mock_write epic.txt from the child", "box", true)
	issue(ep.ID, "Hold the gate", "", "nowhere", false)
	view := func() epic.View {
		var v epic.View
		if err := json.Unmarshal(rest(http.MethodGet, "/api/epics/"+ep.SID+"/integration", nil, http.StatusOK), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	cs.h.kickScheduler()
	var v epic.View
	waitForState(t, 90*time.Second, "the child merged", func() bool {
		v = view()
		return len(v.Merges) == 1 && v.Merges[0].IssueID == child.ID && v.Merges[0].State == epic.MergeMerged
	}, func() string { return epicState(t, cs, ep.ID) })

	other := issue("", "Main work", "mock_write main.txt from main", "box", true)
	cs.h.kickScheduler()
	waitFor(t, 90*time.Second, "the other issue in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, other.ID)
		return err == nil && cur.Status == store.IssueStatusReview
	})
	tasks, err := cs.st.ListTasksByIssue(ctx, other.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks %+v %v", tasks, err)
	}
	gittest.Run(t, tasks[0].Checkouts[0].Path, "config", "user.name", "Machine")
	gittest.Run(t, tasks[0].Checkouts[0].Path, "config", "user.email", "machine@example.com")
	var approved struct {
		Review map[string]any `json:"review"`
	}
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+tasks[0].SID+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &approved)
	if approved.Review["delivery_status"] != string(store.DeliveryStatusDelivered) {
		t.Fatalf("delivery %+v", approved.Review)
	}
	head := gittest.Run(t, origin, "rev-parse", "main")
	flushEvents(t, cs.testHub)
	waitForState(t, 90*time.Second, "main's new head merged into the integration branch", func() bool {
		v = view()
		return len(v.Syncs) == 1 && v.Syncs[0].Head == head && v.Syncs[0].State == epic.SyncMerged
	}, func() string { return fmt.Sprintf("%+v", v.Syncs) })
	shadow, err := cs.h.mods.githost.ShadowPath(repoID)
	if err != nil {
		t.Fatal(err)
	}
	tip := v.Repos[0].Tip
	for _, f := range []string{"epic.txt", "main.txt"} {
		if _, found, err := gitutil.ShowFile(ctx, shadow, tip, f); err != nil || !found {
			t.Fatalf("the integration branch lacks %s: %v", f, err)
		}
	}
	if v.Repos[0].Base != head {
		t.Fatalf("the integration branch's base %s, want main's head %s", v.Repos[0].Base, head)
	}
}
