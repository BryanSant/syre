package provenance_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/provenance/provenancesql"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commit commits the working tree of dir and returns the commit.
func commit(t *testing.T, dir, msg string) string {
	t.Helper()
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", msg)
	return gittest.Run(t, dir, "rev-parse", "HEAD")
}

// --- fakes of the legacy core and the snapshot domain -------------------------------------

type fakeShadows struct{ dirs map[string]string }

func (f fakeShadows) Shadow(_ context.Context, repoID string) (string, error) {
	if d, ok := f.dirs[repoID]; ok {
		return d, nil
	}
	return "", fmt.Errorf("%w: no repo %s", provenance.ErrNotFound, repoID)
}

type fakeSnapshots struct {
	mu      sync.Mutex
	shadows fakeShadows
	views   map[string]snapshot.ChatView
	fetched []snapshot.CommitFetch
}

func (f *fakeSnapshots) List(_ context.Context, chat string) (snapshot.ChatView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.views[chat]
	if !ok {
		return snapshot.ChatView{}, snapshot.ErrNotFound
	}
	return v, nil
}

// FetchCommits plays the snapshot domain whose shadow repo has the commits already.
func (f *fakeSnapshots) FetchCommits(ctx context.Context, fc snapshot.CommitFetch) error {
	f.mu.Lock()
	f.fetched = append(f.fetched, fc)
	f.mu.Unlock()
	dir, err := f.shadows.Shadow(ctx, fc.RepoID)
	if err != nil {
		return err
	}
	have, err := gitutil.HaveObjects(ctx, dir, fc.Commits)
	if err != nil {
		return err
	}
	if len(have) < len(fc.Commits) {
		return snapshot.ErrNotFound
	}
	return gitutil.SetSnapshotRefs(ctx, dir, fc.Pins)
}

type fakeIssues struct{ work provenance.Work }

func (f fakeIssues) Work(context.Context, string, string) (provenance.Work, error) {
	return f.work, nil
}

type fakeChats struct{}

func (fakeChats) Chat(_ context.Context, ref string) (provenance.ChatInfo, error) {
	if ref != "c1" && ref != "C1" {
		return provenance.ChatInfo{}, provenance.ErrNotFound
	}
	return provenance.ChatInfo{ID: "c1", SID: "C1", Agent: "claude", Model: "opus"}, nil
}

func (fakeChats) Prompts(context.Context, string) (map[string]string, error) {
	return map[string]string{"t1": "Write B and make A return 10", "t2": "Make B return 22\nand add C"}, nil
}

// fakeReviews plays the review domain: the work's comments that left the review.
type fakeReviews struct {
	mu       sync.Mutex
	comments []provenance.ReviewComment
}

func (f *fakeReviews) Comments(context.Context, string, string) ([]provenance.ReviewComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provenance.ReviewComment(nil), f.comments...), nil
}

type fakeRepos struct{}

func (fakeRepos) Repo(_ context.Context, ref string) (provenance.Repo, error) {
	switch ref {
	case "r1", "r2", "r3":
		return provenance.Repo{ID: ref, Name: "api-" + ref}, nil
	}
	return provenance.Repo{}, fmt.Errorf("%w: repo %s", provenance.ErrNotFound, ref)
}

// world is a repo with a two-turn work on it, merged by squash, and the domain over it.
type world struct {
	dir   string
	base  string // the work's base on main
	other string // someone else's commit on main meanwhile
	merge string // the squash merge, with Syre's trailers
	// after1 and after2 are the turns' ends (snapshot commits).
	after1, after2 string
	reviews        *fakeReviews
	snaps          *fakeSnapshots
	svc            *provenance.Service
	store          *provenancesql.Store
	work           provenance.Work
	shadows        fakeShadows
	bg             *group
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	gittest.Run(t, t.TempDir(), "init", "-q", "-b", "main", dir)
	w := &world{dir: dir}
	write(t, dir, "a.go", "package a\n\nfunc A() int {\n\treturn 1\n}\n")
	w.base = commit(t, dir, "base")

	// Turn 1 writes b.go and makes A return 10; turn 2 changes B and adds C. Each turn's
	// end is a snapshot commit on the work's branch (HEAD stays the base).
	gittest.Run(t, dir, "checkout", "-q", "-b", "work")
	write(t, dir, "a.go", "package a\n\nfunc A() int {\n\treturn 10\n}\n")
	write(t, dir, "b.go", "package a\n\nfunc B() int { return 2 }\n")
	after1 := commit(t, dir, "syre-snapshot:turn_after")
	write(t, dir, "b.go", "package a\n\nfunc B() int { return 22 }\nfunc C() int { return 3 }\n")
	after2 := commit(t, dir, "syre-snapshot:turn_after")

	// main moved meanwhile; the work lands squashed onto it.
	gittest.Run(t, dir, "checkout", "-q", "main")
	write(t, dir, "c.go", "package a\n\nfunc Other() int { return 7 }\n")
	w.other = commit(t, dir, "someone else's change")
	gittest.Run(t, dir, "checkout", "-q", after2, "--", "a.go", "b.go")
	w.merge = commit(t, dir, "Write B\n\nSyre-Issue: I1\nSyre-Chat: C1")
	w.after1, w.after2 = after1, after2

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// The chat works in two repos (r2 is the same history, to land it another way).
	row := func(repo string, seq int, turn, before, after string) snapshot.RepoView {
		return snapshot.RepoView{ID: fmt.Sprintf("%s-row%d", repo, seq), ChatID: "c1", Seq: seq, TurnID: turn, RepoID: repo, Repo: "api-" + repo,
			MachineID: "m1", State: snapshot.StateStored, Base: w.base, Before: before, BeforeHead: w.base, After: after, AfterHead: w.base,
			CreatedAt: t0.Add(time.Duration(seq) * time.Minute)}
	}
	view := snapshot.ChatView{ChatID: "c1", ChatSID: "C1", LatestSeq: 2, Turns: []snapshot.TurnView{
		{Seq: 1, TurnID: "t1", Repos: []snapshot.RepoView{row("r1", 1, "t1", w.base, after1), row("r2", 1, "t1", w.base, after1)}},
		{Seq: 2, TurnID: "t2", Repos: []snapshot.RepoView{row("r1", 2, "t2", after1, after2), row("r2", 2, "t2", after1, after2)}},
	}}
	shadows := fakeShadows{dirs: map[string]string{"r1": dir, "r2": dir, "r3": dir}}
	w.snaps = &fakeSnapshots{shadows: shadows, views: map[string]snapshot.ChatView{"c1": view}}

	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	w.store = provenancesql.New(db.DB())
	work := provenance.Work{ProjectID: "p1", IssueID: "i1", IssueSID: "I1", IssueTitle: "Write B", TaskID: "t1", TaskSID: "T1", MachineID: "m1",
		Chats: []string{"c1"}, Summary: "B returns 22; C added.", Decisions: []provenance.Decision{{ID: "d1", Author: "C1", Body: "Keep A trivial."}}}
	w.reviews = &fakeReviews{}
	w.work, w.shadows, w.bg = work, shadows, newGroup(t)
	w.svc = provenance.New(provenance.Deps{Store: w.store, Shadows: shadows, Snapshots: w.snaps, Issues: fakeIssues{work: work}, Chats: fakeChats{},
		Repos: fakeRepos{}, Reviews: w.reviews, Background: w.bg})
	return w
}

// group is the hub's background group in small: Go runs fn on a goroutine with the
// group's context; close (the test's cleanup, before the database closes) cancels that
// context and waits for every fn, and Go refuses from then on.
type group struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newGroup(t *testing.T) *group {
	ctx, cancel := context.WithCancel(context.Background())
	g := &group{ctx: ctx, cancel: cancel}
	t.Cleanup(g.close)
	return g
}

func (g *group) Go(fn func(ctx context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn(g.ctx)
	}()
	return true
}

func (g *group) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.cancel()
	g.wg.Wait()
}

// land publishes the merge of repoID at sha and waits until it is recorded.
func (w *world) land(t *testing.T, eventID int64, repoID, sha string) provenance.Merge {
	t.Helper()
	ctx := context.Background()
	ev := events.MergeLanded{ProjectID: "p1", RepoID: repoID, TaskID: "t1", IssueID: "i1", Branch: "main", SHA: sha}
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: eventID, At: time.Now()}, ev); err != nil {
		t.Fatal(err)
	}
	var m provenance.Merge
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		merges, err := w.store.ByWork(ctx, repoID, "I1", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(merges) > 0 {
			return merges[0]
		}
		pending, _ := w.store.Pending(ctx, "", time.Time{})
		for _, p := range pending {
			m = p
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the merge was not recorded: %+v", m)
	return m
}

func TestRecordAttributesHunksToTurns(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	m := w.land(t, 1, "r1", w.merge)
	if m.State != provenance.MergeRecorded || m.Source != provenance.SourceCommit || m.Commit != w.merge || m.From != w.other || m.To != w.merge ||
		m.IssueSID != "I1" || m.ChatSID != "C1" || m.Agent != "claude" || m.Model != "opus" || m.Summary == "" || len(m.Decisions) != 1 {
		t.Fatalf("merge %+v", m)
	}
	if got := gittest.Run(t, w.dir, "rev-parse", "refs/syre/provenance/"+w.merge); got != w.merge {
		t.Fatalf("the merged commit is not pinned in the shadow repo: %q", got)
	}
	_, hunks, err := w.svc.Merge(ctx, m.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range hunks {
		got = append(got, fmt.Sprintf("%s:%d+%d #%d", h.Path, h.Start, h.Count, h.Seq))
		if h.Hash == "" || len(h.Lines) != h.Count {
			t.Errorf("hunk %+v lacks its fingerprints", h)
		}
	}
	// a.go's line 4 is turn 1's; b.go's first two lines are turn 1's, its last two turn 2's.
	// c.go is main's, not the merge's.
	if want := "a.go:4+1 #1 | b.go:1+2 #1 | b.go:3+2 #2"; strings.Join(got, " | ") != want {
		t.Fatalf("hunks %s, want %s", strings.Join(got, " | "), want)
	}
	if hunks[2].Prompt != "Make B return 22 and add C" || hunks[2].ChatSID != "C1" || hunks[2].TurnID != "t2" {
		t.Fatalf("turn 2's hunk %+v", hunks[2])
	}

	// A second delivery of the same event, or of the same commit, records nothing new.
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 1, At: time.Now()}, events.MergeLanded{RepoID: "r1", TaskID: "t1", SHA: w.merge}); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.OnMergeLanded(ctx, events.Meta{ID: 9, At: time.Now()}, events.MergeLanded{RepoID: "r1", TaskID: "t1", SHA: w.merge}); err != nil {
		t.Fatal(err)
	}
	if merges, _ := w.store.ByWork(ctx, "r1", "I1", "", 10); len(merges) != 1 {
		t.Fatalf("merges after replays: %d", len(merges))
	}
}

func TestBlameLineConfidence(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.land(t, 1, "r1", w.merge)

	// Exact: git blame names the merge.
	b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 3, Commit: w.merge})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceExact || b.Origin != w.merge || b.Hunk == nil || b.Hunk.Seq != 2 || b.Merge.IssueSID != "I1" ||
		b.Text != "func B() int { return 22 }" || b.Match != nil {
		t.Fatalf("exact %+v", b)
	}
	// No commit: the repo's newest recorded merge.
	if b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "a.go", Line: 4}); err != nil || b.Confidence != provenance.ConfidenceExact ||
		b.Commit != w.merge || b.Hunk.Seq != 1 {
		t.Fatalf("default commit %+v %v", b, err)
	}
	// None: main's own line.
	if b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "c.go", Line: 3, Commit: w.merge}); err != nil ||
		b.Confidence != provenance.ConfidenceNone || b.Merge != nil || b.Origin != w.other {
		t.Fatalf("someone else's line %+v %v", b, err)
	}

	// The history is squashed outside Syre: one root commit with the merge's tree and no
	// trailers. git blame names it, it is not recorded: the fingerprints find turn 2.
	squashed := gittest.Run(t, w.dir, "commit-tree", w.merge+"^{tree}", "-m", "squashed")
	b, err = w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 4, Commit: squashed})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceFingerprint || b.Origin != squashed || b.Hunk == nil || b.Hunk.Seq != 2 || b.Merge.Commit != w.merge ||
		b.Match == nil || b.Match.Of != 2 || b.Match.Context != 2 {
		t.Fatalf("after a squash %+v", b)
	}

	// Rebased keeping the message: the trailers name the work.
	rebased := gittest.Run(t, w.dir, "commit-tree", w.merge+"^{tree}", "-p", w.base, "-m", "Write B (rebased)\n\nSyre-Issue: I1\nSyre-Chat: C1")
	b, err = w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "a.go", Line: 4, Commit: rebased})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceTrailer || b.Origin != rebased || b.Hunk == nil || b.Hunk.Seq != 1 {
		t.Fatalf("rebased %+v", b)
	}

	// A commit the hub never saw: the asker's text is matched (and said to be probable).
	b, err = w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 9, Commit: strings.Repeat("f", 40),
		Text: "func C() int { return 3 }", Before: []string{"func B() int { return 22 }"}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceFingerprint || b.Commit != "" || b.Hunk.Seq != 2 || !strings.Contains(b.Note, "does not have commit") ||
		b.Match.Context != 1 || b.Match.Of != 1 {
		t.Fatalf("unknown commit %+v", b)
	}
	// ... and without text there is nothing to go on.
	if b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 9, Commit: strings.Repeat("f", 40)}); err != nil ||
		b.Confidence != provenance.ConfidenceNone {
		t.Fatalf("unknown commit without text %+v %v", b, err)
	}
}

func TestBlameFileRanges(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	m := w.land(t, 1, "r1", w.merge)
	fb, err := w.svc.BlameFile(ctx, "r1", "b.go", w.merge)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range fb.Ranges {
		got = append(got, fmt.Sprintf("%d-%d %s #%d", r.Start, r.End, r.Confidence, r.Seq))
	}
	if want := "1-2 exact #1 | 3-4 exact #2"; strings.Join(got, " | ") != want || fb.Lines != 4 || len(fb.Merges) != 1 || fb.Merges[m.ID].IssueSID != "I1" {
		t.Fatalf("ranges %s (want %s), %+v", strings.Join(got, " | "), want, fb)
	}

	// After a squash the same file is attributed by fingerprint.
	squashed := gittest.Run(t, w.dir, "commit-tree", w.merge+"^{tree}", "-m", "squashed")
	if fb, err = w.svc.BlameFile(ctx, "r1", "b.go", squashed); err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, r := range fb.Ranges {
		got = append(got, fmt.Sprintf("%d-%d %s #%d", r.Start, r.End, r.Confidence, r.Seq))
	}
	// Line 2 (blank) has no fingerprint of its own: the three lines around it place it.
	if want := "1-2 fingerprint #1 | 3-4 fingerprint #2"; strings.Join(got, " | ") != want {
		t.Fatalf("ranges after a squash %s, want %s", strings.Join(got, " | "), want)
	}
}

func TestRecordFromSnapshotsWithoutCommit(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	// The forge did not say which commit landed: the hunks come from the snapshots.
	m := w.land(t, 2, "r2", "")
	if m.Source != provenance.SourceSnapshots || m.Commit != "" || m.From != w.base {
		t.Fatalf("merge %+v", m)
	}
	// git blame names the merge commit, which is not recorded, but its trailers name the
	// work: its hunk is found by fingerprint.
	b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r2", Path: "b.go", Line: 3, Commit: w.merge})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceTrailer || b.Hunk == nil || b.Hunk.Seq != 2 || b.Merge.ID != m.ID {
		t.Fatalf("blame %+v", b)
	}
}

func TestCommitMessageTrailers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if got := w.svc.CommitMessage(ctx, "r1", "Write B\n", "I1", "C1"); got != "Write B\n\nSyre-Issue: I1\nSyre-Chat: C1" {
		t.Fatalf("message %q", got)
	}
	if got := w.svc.CommitMessage(ctx, "r1", "Chat work", "", "C9"); got != "Chat work\n\nSyre-Chat: C9" {
		t.Fatalf("message without an issue %q", got)
	}
	set, err := w.svc.SetRepoSettings(ctx, provenance.RepoSettings{RepoID: "r1", Trailers: false})
	if err != nil || set.Trailers {
		t.Fatalf("settings %+v %v", set, err)
	}
	if got := w.svc.CommitMessage(ctx, "r1", "Write B", "I1", "C1"); got != "Write B" {
		t.Fatalf("opted out %q", got)
	}
	if set, err := w.svc.RepoSettings(ctx, "r2"); err != nil || !set.Trailers {
		t.Fatalf("default settings %+v %v", set, err)
	}
}

func TestForgetDeletedRepoAndProject(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.land(t, 1, "r1", w.merge)
	w.land(t, 2, "r2", "")
	if err := w.svc.OnRepoDeleted(ctx, events.Meta{}, events.RepoDeleted{RepoID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if merges, _ := w.store.ByWork(ctx, "r1", "I1", "", 10); len(merges) != 0 {
		t.Fatalf("r1's merges after its deletion: %d", len(merges))
	}
	if hunks, _ := w.store.PathHunks(ctx, "r1", "b.go", 10); len(hunks) != 0 {
		t.Fatalf("r1's hunks after its deletion: %d", len(hunks))
	}
	if err := w.svc.OnProjectDeleted(ctx, events.Meta{}, events.ProjectDeleted{ProjectID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if merges, _ := w.store.ByWork(ctx, "r2", "I1", "", 10); len(merges) != 0 {
		t.Fatalf("the project's merges after its deletion: %d", len(merges))
	}
}

// A rebase delivery lands the work's own commits, copied onto the moved main: the
// delivered range starts where they left main (their patch ids are the branch's), so
// turn 1's commit is delivered too, not only the last one.
func TestRecordRebasedDelivery(t *testing.T) {
	w := newWorld(t)
	dir := w.dir
	gittest.Run(t, dir, "checkout", "-q", "-b", "rebased-work", w.base)
	write(t, dir, "d.go", "package a\n\nfunc D() int { return 4 }\n")
	c1 := commit(t, dir, "turn 1 commits D")
	write(t, dir, "e.go", "package a\n\nfunc E() int { return 5 }\n")
	c2 := commit(t, dir, "turn 2 commits E")
	gittest.Run(t, dir, "checkout", "-q", "-b", "landed", w.other)
	gittest.Run(t, dir, "cherry-pick", c1, c2)
	landed := gittest.Run(t, dir, "rev-parse", "HEAD")

	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	row := func(seq int, turn, before, after string) snapshot.RepoView {
		return snapshot.RepoView{ID: fmt.Sprintf("r3-row%d", seq), ChatID: "c1", Seq: seq, TurnID: turn, RepoID: "r3", Repo: "api-r3", MachineID: "m1",
			State: snapshot.StateStored, Base: w.base, Before: before, BeforeHead: before, After: after, AfterHead: after, CreatedAt: t0.Add(time.Duration(seq) * time.Minute)}
	}
	w.snaps.mu.Lock()
	v := w.snaps.views["c1"]
	v.Turns[0].Repos = append(v.Turns[0].Repos, row(1, "t1", w.base, c1))
	v.Turns[1].Repos = append(v.Turns[1].Repos, row(2, "t2", c1, c2))
	w.snaps.views["c1"] = v
	w.snaps.mu.Unlock()

	m := w.land(t, 3, "r3", landed)
	if m.From != w.other || m.To != landed {
		t.Fatalf("delivered range %s..%s, want %s..%s", m.From, m.To, w.other, landed)
	}
	_, hunks, err := w.svc.Merge(context.Background(), m.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range hunks {
		got = append(got, fmt.Sprintf("%s:%d+%d #%d", h.Path, h.Start, h.Count, h.Seq))
	}
	if want := "d.go:1+3 #1 | e.go:1+3 #2"; strings.Join(got, " | ") != want {
		t.Fatalf("hunks %s, want %s", strings.Join(got, " | "), want)
	}
}

// The work's review comments land with the merge: a comment on turn 1's line that turn 2
// rewrote follows the rewrite into the merged commit, and a lookup of that line (or of a
// line of its hunk) returns it; a whole-file comment comes with any line of its file; a
// comment of another repo, and one on lines the blamed hunk does not hold, do not.
func TestReviewCommentsOnBlamedLines(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	w.reviews.comments = []provenance.ReviewComment{
		{ID: "rc1", SID: "RC1", RepoID: "r1", Path: "b.go", Side: provenance.SideNew, LineStart: 3, LineEnd: 3, Commit: w.after1, Author: "alice",
			Body: "Return 22, not 2.", Round: 1, Status: provenance.CommentOutdated, At: at},
		{ID: "rc2", SID: "RC2", RepoID: "r1", Path: "b.go", Side: provenance.SideNew, LineStart: 1, LineEnd: 1, Commit: w.after2, Author: "bob",
			Body: "Name the package.", Round: 2, Status: provenance.CommentSent, At: at.Add(time.Minute)},
		{ID: "rc3", SID: "RC3", RepoID: "r1", Path: "a.go", Side: provenance.SideFile, Commit: w.after2, Author: "alice",
			Body: strings.Repeat("Keep A trivial. ", 40), Status: provenance.CommentResolved, At: at.Add(2 * time.Minute)},
		{ID: "rc4", SID: "RC4", RepoID: "r2", Path: "b.go", Side: provenance.SideNew, LineStart: 3, LineEnd: 3, Commit: w.after1, Author: "carol",
			Body: "Another repo's.", Round: 1, Status: provenance.CommentSent, At: at},
	}
	m := w.land(t, 1, "r1", w.merge)
	stored, err := w.store.Comments(ctx, m.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range stored {
		got = append(got, fmt.Sprintf("%s %s:%d-%d", c.ID, c.Path, c.Start, c.End))
	}
	// rc1 was on turn 1's line 3, which turn 2 made lines 3-4; rc2 is where it was.
	if want := "rc1 b.go:3-4 | rc2 b.go:1-1 | rc3 a.go:0-0"; strings.Join(got, " | ") != want {
		t.Fatalf("stored comments %s, want %s", strings.Join(got, " | "), want)
	}
	if n := len([]rune(stored[2].Body)); n != provenance.DefaultConfig.CommentRunes {
		t.Fatalf("a long comment kept %d runes", n)
	}

	ids := func(b provenance.LineBlame) string {
		var out []string
		for _, c := range b.Comments {
			out = append(out, c.ID+" "+string(c.Anchor))
		}
		return strings.Join(out, ", ")
	}
	cases := []struct {
		path   string
		line   int
		commit string
		want   string
	}{
		{"b.go", 3, w.merge, "rc1 line"},
		{"b.go", 4, w.merge, "rc1 line"},
		{"b.go", 1, w.merge, "rc2 line"},
		{"a.go", 4, w.merge, "rc3 file"},
	}
	for _, c := range cases {
		b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: c.path, Line: c.line, Commit: c.commit})
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(b); got != c.want {
			t.Errorf("%s:%d comments %q, want %q (%+v)", c.path, c.line, got, c.want, b.Comments)
		}
	}
	b, err := w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 3, Commit: w.merge})
	if err != nil {
		t.Fatal(err)
	}
	if c := b.Comments[0]; c.Author != "alice" || c.Round != 1 || c.Status != provenance.CommentOutdated || c.Body != "Return 22, not 2." ||
		c.LineStart != 3 || c.Commit != w.after1 {
		t.Fatalf("comment %+v", c)
	}

	// After a squash outside Syre the line is a fingerprint match: its hunk's comments.
	squashed := gittest.Run(t, w.dir, "commit-tree", w.merge+"^{tree}", "-m", "squashed")
	b, err = w.svc.BlameLine(ctx, provenance.LineQuery{Repo: "r1", Path: "b.go", Line: 4, Commit: squashed})
	if err != nil {
		t.Fatal(err)
	}
	if b.Confidence != provenance.ConfidenceFingerprint || ids(b) != "rc1 hunk" {
		t.Fatalf("after a squash %s %q", b.Confidence, ids(b))
	}

	// The comments go with their repo.
	if err := w.svc.OnRepoDeleted(ctx, events.Meta{}, events.RepoDeleted{RepoID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if left, _ := w.store.Comments(ctx, m.ID, ""); len(left) != 0 {
		t.Fatalf("comments after the repo's deletion %+v", left)
	}
}

// blockingSnapshots holds a merge's computing in its first read until the hub's lifetime
// ends, as a slow git command in the shadow repo would.
type blockingSnapshots struct {
	*fakeSnapshots
	entered chan struct{}
	mu      sync.Mutex
	running int
}

func (b *blockingSnapshots) List(ctx context.Context, chat string) (snapshot.ChatView, error) {
	b.mu.Lock()
	b.running++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.running--
		b.mu.Unlock()
	}()
	b.entered <- struct{}{}
	<-ctx.Done()
	return snapshot.ChatView{}, ctx.Err()
}

// The hub's shutdown cancels a merge's computing and waits for it, so nothing of it runs
// once the database and the shadow repos are closed; a merge landing during the shutdown
// starts none.
func TestShutdownWaitsForAMergesProvenance(t *testing.T) {
	w := newWorld(t)
	snaps := &blockingSnapshots{fakeSnapshots: w.snaps, entered: make(chan struct{}, 2)}
	bg := newGroup(t)
	svc := provenance.New(provenance.Deps{Store: w.store, Shadows: w.shadows, Snapshots: snaps, Issues: fakeIssues{work: w.work}, Chats: fakeChats{},
		Repos: fakeRepos{}, Reviews: w.reviews, Background: bg})
	ctx := context.Background()
	land := func(id int64, sha string) error {
		return svc.OnMergeLanded(ctx, events.Meta{ID: id, At: time.Now()},
			events.MergeLanded{ProjectID: "p1", RepoID: "r1", TaskID: "t1", IssueID: "i1", Branch: "main", SHA: sha})
	}
	if err := land(1, w.merge); err != nil {
		t.Fatal(err)
	}
	select {
	case <-snaps.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the merge's computing never started")
	}
	bg.close()
	snaps.mu.Lock()
	running := snaps.running
	snaps.mu.Unlock()
	if running != 0 {
		t.Fatalf("%d computations still run after the shutdown", running)
	}
	if err := land(2, w.other); err != nil {
		t.Fatal(err)
	}
	if pending, err := w.store.Pending(ctx, "", time.Time{}); err != nil || len(pending) != 2 {
		t.Fatalf("pending merges %d %v, want both", len(pending), err)
	}
	select {
	case <-snaps.entered:
		t.Fatal("a merge landing during the shutdown was computed")
	case <-time.After(200 * time.Millisecond):
	}
}
