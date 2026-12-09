// Package trackertest is the contract every tracker adapter is held to: one suite, run by
// each adapter's tests against its own fake of the tracker (an httptest server speaking
// the tracker's API from recorded fixtures, or a real ka store), through the real Syncer
// and a real SQLite store. What a tracker cannot represent is skipped by its
// capabilities and by what its Remote reports.
package trackertest

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/tracker"
)

// Issue is an issue as a person sees it in the tracker, in Syre's words.
type Issue struct {
	Title    string
	Body     string
	Labels   []string
	Priority string // P0..P3, "" none
	// Status is what the tracker shows in Syre's statuses ("" when it cannot say: GitHub
	// Issues has no "running").
	Status     store.IssueStatus
	Acceptance []store.AcceptanceItem
	// Claimed: the tracker shows Syre holding the issue (a ka claim, Syre's account as
	// the assignee).
	Claimed bool
}

// Remote is the tracker's side: what a person does there and sees.
type Remote interface {
	// Create files an issue as a person would and returns its external id.
	Create(t *testing.T, in Issue) string
	// Retitle changes an issue's title as a person would.
	Retitle(t *testing.T, id, title string)
	// Get reads an issue as the tracker shows it.
	Get(t *testing.T, id string) Issue
	// Writes counts the changes made to the tracker's issues so far (by anyone).
	Writes() int
}

type harness struct {
	st   *sqlite.SQLiteStore
	sy   *tracker.Syncer
	trk  store.Tracker
	proj store.Project
	repo store.Repo
}

func (h *harness) sync(t *testing.T) {
	t.Helper()
	cur, err := h.st.GetTracker(context.Background(), h.trk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.sy.SyncOne(context.Background(), cur); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func (h *harness) issue(t *testing.T, ext string) store.Issue {
	t.Helper()
	tk, err := h.st.IssueByExternalRef(context.Background(), h.trk.ID, ext)
	if err != nil {
		t.Fatalf("the issue of %s: %v", ext, err)
	}
	return tk
}

func (h *harness) ext(t *testing.T, issueID string) string {
	t.Helper()
	refs, err := h.st.ListExternalRefs(context.Background(), issueID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refs {
		if r.Tracker == h.trk.ID {
			return r.ExternalID
		}
	}
	t.Fatalf("issue %s has no ref in the tracker", issueID)
	return ""
}

// Run drives tr through the contract against remote:
//
//  1. a person's issue is pulled with its title, body, labels, priority, status (and
//     acceptance items);
//  2. a cycle with nothing changed writes nothing to the tracker;
//  3. Syre leasing it (and checking an item) shows in the tracker as far as it can;
//  4. a person's retitle is pulled, and Syre keeps the status while it works the issue;
//  5. an issue filed in Syre appears in the tracker with its title and priority;
//  6. Syre marking the issue done shows as done.
func Run(t *testing.T, tr tracker.Tracker, remote Remote) {
	ctx := context.Background()
	h := newHarness(t, tr)
	caps := tr.Capabilities()

	in := Issue{Title: "Fix login refresh", Body: "Users are logged out after a token refresh.", Labels: []string{"backend"},
		Priority: "P1", Status: store.IssueStatusReady}
	if caps.Acceptance {
		in.Acceptance = []store.AcceptanceItem{{Text: "a refresh keeps the session"}, {Text: "covered by a test"}}
	}
	id := remote.Create(t, in)
	h.sync(t)

	tk := h.issue(t, id)
	if tk.Title != in.Title || strings.TrimSpace(tk.Body) != in.Body || tk.Priority != "P1" || tk.Status != store.IssueStatusReady || !slices.Contains(tk.Labels, "backend") {
		t.Fatalf("1. pulled issue = title %q body %q priority %q status %q labels %v", tk.Title, tk.Body, tk.Priority, tk.Status, tk.Labels)
	}
	if caps.Acceptance && (len(tk.Acceptance) != 2 || tk.Acceptance[0].Text != in.Acceptance[0].Text) {
		t.Fatalf("1. pulled acceptance = %+v", tk.Acceptance)
	}

	writes := remote.Writes()
	h.sync(t)
	if n := remote.Writes() - writes; n != 0 {
		t.Fatalf("2. a cycle with nothing changed wrote %d times to the tracker", n)
	}

	time.Sleep(10 * time.Millisecond)
	if err := h.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: h.repo.ID}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := h.st.ClaimIssue(ctx, tk.ID, "w1", "task-1", time.Now().UTC(), time.Hour)
	if err != nil || !ok {
		t.Fatalf("3. lease: %v %v", ok, err)
	}
	if caps.Acceptance {
		time.Sleep(5 * time.Millisecond)
		leased.Acceptance[0].Done = true
		if _, err := h.st.UpdateIssue(ctx, leased); err != nil {
			t.Fatal(err)
		}
	}
	h.sync(t)
	got := remote.Get(t, id)
	if caps.Claims && !got.Claimed {
		t.Fatalf("3. the tracker does not show Syre's claim: %+v", got)
	}
	if got.Status != "" && got.Status != store.IssueStatusRunning {
		t.Fatalf("3. the tracker shows status %q while Syre runs the issue", got.Status)
	}
	if caps.Acceptance && (len(got.Acceptance) != 2 || !got.Acceptance[0].Done || got.Acceptance[1].Done) {
		t.Fatalf("3. the tracker's acceptance = %+v", got.Acceptance)
	}

	remote.Retitle(t, id, "Fix login refresh (all clients)")
	h.sync(t)
	tk = h.issue(t, id)
	if tk.Title != "Fix login refresh (all clients)" || tk.Status != store.IssueStatusRunning {
		t.Fatalf("4. after a person's retitle: title %q status %q", tk.Title, tk.Status)
	}

	filed, err := h.st.CreateIssue(ctx, store.Issue{ProjectID: h.proj.ID, Kind: store.IssueKindBug, Title: "Followup from Syre",
		Body: "Found while fixing the refresh.", Priority: "P0", Status: store.IssueStatusBacklog})
	if err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	fg := remote.Get(t, h.ext(t, filed.ID))
	if fg.Title != "Followup from Syre" || fg.Priority != "P0" || (fg.Status != "" && fg.Status != store.IssueStatusBacklog) {
		t.Fatalf("5. the tracker shows Syre's issue as %+v", fg)
	}

	time.Sleep(10 * time.Millisecond)
	if _, ok, err := h.st.ReleaseIssue(ctx, tk.ID, store.IssueStatusDone); err != nil || !ok {
		t.Fatalf("6. release done: %v %v", ok, err)
	}
	h.sync(t)
	got = remote.Get(t, id)
	if got.Status != store.IssueStatusDone || got.Claimed {
		t.Fatalf("6. the tracker shows the done issue as %+v", got)
	}
	writes = remote.Writes()
	h.sync(t)
	if n := remote.Writes() - writes; n != 0 {
		t.Fatalf("6. the cycle after Syre's push wrote %d times (its echo was taken for a change)", n)
	}
	if tk = h.issue(t, id); tk.Status != store.IssueStatusDone {
		t.Fatalf("6. Syre's status after the echo = %q", tk.Status)
	}
}

func newHarness(t *testing.T, tr tracker.Tracker) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // the test's database goes with its directory
	if err := st.CreateProject(ctx, store.Project{Name: "auth"}); err != nil {
		t.Fatal(err)
	}
	projs, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proj := projs[len(projs)-1]
	if err := st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: "https://example.com/api.git"}); err != nil {
		t.Fatal(err)
	}
	repos, err := st.ListRepos(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	trk := store.Tracker{ID: "contract-" + tr.Kind(), ProjectID: proj.ID, Kind: tr.Kind(), Enabled: true, ConfigJSON: "{}"}
	if err := st.CreateTracker(ctx, trk); err != nil {
		t.Fatal(err)
	}
	sy := &tracker.Syncer{Store: st, Factories: map[string]tracker.Factory{
		tr.Kind(): func(context.Context, store.Tracker) (tracker.Tracker, error) { return tr, nil },
	}}
	return &harness{st: st, sy: sy, trk: trk, proj: proj, repo: repos[0]}
}
