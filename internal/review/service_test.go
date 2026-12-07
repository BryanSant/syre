package review_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/review/reviewsql"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// --- fakes --------------------------------------------------------------------------------

// turn is one of the author chat's turns as the fake snapshot domain has it.
type turn struct{ before, after string }

// fakeSnaps is the snapshot domain over one repository that stands in for the shadow
// repo: each turn is a commit of the work.
type fakeSnaps struct {
	dir   string
	base  string
	mu    sync.Mutex
	turns []turn
}

func (f *fakeSnaps) List(_ context.Context, chat string) (snapshot.ChatView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if chat != "chat-1" {
		return snapshot.ChatView{}, snapshot.ErrNotFound
	}
	v := snapshot.ChatView{ChatID: "chat-1", ChatSID: "c1abc", LatestSeq: len(f.turns), Turns: []snapshot.TurnView{}}
	for i, t := range f.turns {
		v.Turns = append(v.Turns, snapshot.TurnView{Seq: i + 1, Repos: []snapshot.RepoView{{Seq: i + 1, RepoID: "repo-1", Repo: "api",
			State: snapshot.StateStored, Base: f.base, Before: t.before, BeforeHead: t.before, After: t.after, AfterHead: t.after}}})
	}
	return v, nil
}

func (f *fakeSnaps) span(req snapshot.DiffRequest) (from, to string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.turns) == 0 {
		return "", "", snapshot.ErrNotFound
	}
	last := f.turns[len(f.turns)-1]
	switch req.Scope {
	case snapshot.ScopeMergeBase:
		return f.base, last.after, nil
	case snapshot.ScopeLastTurn, "":
		return last.before, last.after, nil
	case snapshot.ScopeLastCommit:
		return last.after, last.after, nil
	case snapshot.ScopeTurnRange:
		end := last
		if req.ToSeq > 0 {
			end = f.turns[req.ToSeq-1]
		}
		return f.turns[req.FromSeq-1].before, end.after, nil
	case snapshot.ScopeCommits:
		return req.From, req.To, nil
	}
	return "", "", snapshot.ErrInvalid
}

func (f *fakeSnaps) Diff(ctx context.Context, req snapshot.DiffRequest) (snapshot.DiffView, error) {
	from, to, err := f.span(req)
	if err != nil {
		return snapshot.DiffView{}, err
	}
	d, err := gitutil.DiffSnapshots(ctx, f.dir, from, to)
	if err != nil {
		return snapshot.DiffView{}, err
	}
	return snapshot.DiffView{ChatID: "chat-1", RepoID: "repo-1", Repo: "api", Scope: req.Scope, From: from, To: to, Files: d.Files, Stats: d.Stats}, nil
}

func (f *fakeSnaps) File(ctx context.Context, req snapshot.DiffRequest, path, _ string) (snapshot.FileView, error) {
	from, to, err := f.span(req)
	if err != nil {
		return snapshot.FileView{}, err
	}
	side := func(c string) snapshot.FileSide {
		a, _ := gitutil.ReadFileAtCommit(ctx, f.dir, c, path, 0)
		return snapshot.FileSide{Exists: a.Exists, Blob: a.Blob, Size: a.Size, Text: string(a.Data)}
	}
	return snapshot.FileView{Repo: "api", Path: path, From: from, To: to, Before: side(from), After: side(to)}, nil
}

// fakeShadows: every repo's shadow repo is the work repository.
type fakeShadows struct{ dir string }

func (f fakeShadows) Shadow(context.Context, string) (string, error) { return f.dir, nil }

// fakeWork knows one issue, its task and its author chat.
type fakeWork struct{}

func (fakeWork) Subject(_ context.Context, ref review.SubjectRef) (review.Subject, error) {
	if ref.Task != "task-1" && ref.Task != "t1abc" && ref.Issue != "issue-1" && ref.Chat != "chat-1" {
		return review.Subject{}, review.ErrNotFound
	}
	return review.Subject{Kind: review.SubjectIssue, ID: "issue-1", SID: "SYR-1", Title: "Count words", ProjectID: "p1", IssueID: "issue-1",
		TaskID: "task-1", ChatID: "chat-1", Acceptance: []string{"Counts words"}, Repos: []review.SubjectRepo{{RepoID: "repo-1", Repo: "api", Branch: "syre/x"}}}, nil
}

// fakeReviewers plays the reviewer chats: answers are set per chat.
type fakeReviewers struct {
	mu      sync.Mutex
	n       int
	prompts map[string]string
	states  map[string]review.ReviewerState
	closed  []string
	refuse  error
}

func (f *fakeReviewers) Create(context.Context, review.ReviewerRequest) (review.Reviewer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		return review.Reviewer{}, f.refuse
	}
	f.n++
	return review.Reviewer{ChatID: "rv-" + string(rune('0'+f.n)), Agent: "codex"}, nil
}

func (f *fakeReviewers) Send(_ context.Context, chat, prompt string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prompts[chat] = prompt
	f.states[chat] = review.ReviewerState{Working: true}
	return nil
}

func (f *fakeReviewers) State(_ context.Context, chat string) (review.ReviewerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[chat]
	if !ok {
		return review.ReviewerState{}, review.ErrNotFound
	}
	return st, nil
}

func (f *fakeReviewers) Close(_ context.Context, chat string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, chat)
}

func (f *fakeReviewers) answer(chat, reply string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[chat] = review.ReviewerState{Reply: reply}
}

// fakeRuns records what the verdicts did to the run.
type fakeRuns struct {
	mu        sync.Mutex
	completed []review.Run
	escalated []review.Run
	turns     []string
	comments  []string
}

func (f *fakeRuns) Complete(_ context.Context, r review.Run) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completed = append(f.completed, r)
}

func (f *fakeRuns) Escalate(_ context.Context, r review.Run) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.escalated = append(f.escalated, r)
}

func (f *fakeRuns) SendTurn(_ context.Context, _, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.turns = append(f.turns, text)
	return nil
}

func (f *fakeRuns) Comment(_ context.Context, _, author, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comments = append(f.comments, author+": "+body)
}

func (f *fakeRuns) RetryLimit(context.Context, string) int { return 2 }

// fakeDelivery records the verdicts it carried out.
type fakeDelivery struct{ decisions []review.Decision }

func (f *fakeDelivery) Decide(_ context.Context, d review.Decision) (review.Outcome, error) {
	f.decisions = append(f.decisions, d)
	if d.Verdict == review.VerdictChangesRequested {
		return review.Outcome{Via: review.ViaTurn}, nil
	}
	return review.Outcome{}, nil
}

// --- the world ----------------------------------------------------------------------------

type world struct {
	dbPath    string
	store     *reviewsql.Store
	bus       *events.Bus
	snaps     *fakeSnaps
	reviewers *fakeReviewers
	runs      *fakeRuns
	delivery  *fakeDelivery
	svc       *review.Service
	clock     time.Time
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	writeFile(t, dir, "a.go", "package a\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() {}\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	w := &world{dbPath: filepath.Join(t.TempDir(), "hub.db"), snaps: &fakeSnaps{dir: dir, base: git(t, dir, "rev-parse", "HEAD")},
		reviewers: &fakeReviewers{prompts: map[string]string{}, states: map[string]review.ReviewerState{}}, runs: &fakeRuns{}, delivery: &fakeDelivery{},
		clock: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	w.open(t)
	return w
}

// open builds the store and Service over the database (again: a hub restart).
func (w *world) open(t *testing.T) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), w.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ob := eventsql.New(db.DB())
	w.store, w.bus = reviewsql.New(db.DB(), ob), events.New(ob, nil)
	w.svc = review.New(review.Deps{Store: w.store, Work: fakeWork{}, Snapshots: w.snaps, Shadows: fakeShadows{w.snaps.dir}, Reviewers: w.reviewers,
		Runs: w.runs, Delivery: w.delivery, Events: w.bus, Config: review.Config{SettleTimeout: time.Second, SettlePoll: 10 * time.Millisecond},
		Now: func() time.Time { w.clock = w.clock.Add(time.Second); return w.clock }})
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// turn is one turn of the author's chat: its files written and committed.
func (w *world) turn(t *testing.T, files map[string]string) string {
	t.Helper()
	before := git(t, w.snaps.dir, "rev-parse", "HEAD")
	for name, content := range files {
		writeFile(t, w.snaps.dir, name, content)
	}
	git(t, w.snaps.dir, "add", "-A")
	git(t, w.snaps.dir, "commit", "-q", "-m", "turn")
	after := git(t, w.snaps.dir, "rev-parse", "HEAD")
	w.snaps.mu.Lock()
	w.snaps.turns = append(w.snaps.turns, turn{before: before, after: after})
	w.snaps.mu.Unlock()
	return after
}

func fileOf(t *testing.T, d review.DiffView, path string) review.FileEntry {
	t.Helper()
	for _, r := range d.Repos {
		for _, f := range r.Files {
			if f.Path == path {
				return f
			}
		}
	}
	t.Fatalf("no %s in %+v", path, d)
	return review.FileEntry{}
}

// --- tests ---------------------------------------------------------------------------------

// A file stays seen while its blob is the one the person saw; a turn that changes it makes
// it unseen again, and "since I last saw it" diffs from where they saw it.
func TestSeenFollowsTheBlob(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	end1 := w.turn(t, map[string]string{"a.go": "package a\n\nfunc A() int {\n\treturn 2\n}\n\nfunc B() {}\n", "b.go": "package a\n"})
	q := review.DiffQuery{Task: "task-1", Scope: review.ScopeMergeBase, Reviewer: "ann"}
	d, err := w.svc.Diff(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Repos) != 1 || d.Repos[0].SeenFiles != 0 || len(d.Repos[0].Files) != 2 {
		t.Fatalf("diff %+v", d)
	}
	if n, err := w.svc.MarkAllSeen(ctx, q); err != nil || n != 2 {
		t.Fatalf("mark all seen %d %v", n, err)
	}
	if d, _ = w.svc.Diff(ctx, q); d.Repos[0].SeenFiles != 2 || !fileOf(t, d, "a.go").Seen {
		t.Fatalf("after mark all seen %+v", d)
	}
	// Another person has seen nothing.
	if d, _ := w.svc.Diff(ctx, review.DiffQuery{Task: "task-1", Reviewer: "bob"}); d.Repos[0].SeenFiles != 0 {
		t.Fatalf("bob's diff %+v", d)
	}
	// The next turn changes a.go: it is unseen again, b.go stays seen.
	w.turn(t, map[string]string{"a.go": "package a\n\nfunc A() int {\n\treturn 3\n}\n\nfunc B() {}\n"})
	d, _ = w.svc.Diff(ctx, q)
	if a, b := fileOf(t, d, "a.go"), fileOf(t, d, "b.go"); a.Seen || a.SeenCommit != end1 || !b.Seen {
		t.Fatalf("after turn 2: a %+v b %+v", a, b)
	}
	f, err := w.svc.File(ctx, review.FileQuery{DiffQuery: q, Path: "a.go", SinceSeen: true})
	if err != nil || f.File.From != end1 || !strings.Contains(f.File.Before.Text, "return 2") || !strings.Contains(f.File.After.Text, "return 3") {
		t.Fatalf("since seen %+v %v", f, err)
	}
	// Unseeing one file.
	if _, err := w.svc.SetSeen(ctx, review.SeenRequest{Task: "task-1", Reviewer: "ann", Repo: "api", Path: "b.go", Seen: false}); err != nil {
		t.Fatal(err)
	}
	if d, _ = w.svc.Diff(ctx, q); fileOf(t, d, "b.go").Seen {
		t.Fatal("b.go is still seen")
	}
	if _, err := w.svc.SetSeen(ctx, review.SeenRequest{Task: "task-1", Reviewer: "ann", Repo: "web", Path: "b.go", Seen: true, Commit: end1}); !errors.Is(err, review.ErrNotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
}

// Request changes compiles the open comments and the summary into one Markdown block,
// the same for the same comments whatever their order; they are sent with the round; a
// later turn that changes a comment's lines outdates it, one that does not leaves it.
func TestRequestChangesCompilesAndOutdates(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	end1 := w.turn(t, map[string]string{
		"a.go": "package a\n\nfunc A() int {\n\treturn 2\n}\n\nfunc B() {}\n\nfunc C() {}\n\nfunc D() {}\n",
		"b.go": "package a // `quoted`\n",
	})
	add := func(path string, side review.Side, start, end int, body string) review.Comment {
		t.Helper()
		c, err := w.svc.AddComment(ctx, review.NewComment{Task: "task-1", Author: "ann", Repo: "api", Path: path, Side: side, LineStart: start, LineEnd: end,
			Commit: end1, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	late := add("a.go", review.SideNew, 11, 11, "Name D better.")
	ret := add("a.go", review.SideNew, 3, 5, "Return the count,\nnot a constant.")
	file := add("b.go", review.SideFile, 0, 0, "Split this file.")
	if !strings.HasPrefix(ret.SID, "rc") {
		t.Fatalf("comment sid %q", ret.SID)
	}
	for _, bad := range []review.NewComment{
		{Task: "task-1", Repo: "api", Path: "a.go", Side: review.SideNew, LineStart: 0, Commit: end1, Body: "x"},
		{Task: "task-1", Repo: "api", Path: "../a.go", Side: review.SideNew, LineStart: 1, Commit: end1, Body: "x"},
		{Task: "task-1", Repo: "api", Path: "a.go", Side: "middle", LineStart: 1, Commit: end1, Body: "x"},
		{Task: "task-1", Repo: "api", Path: "a.go", Side: review.SideNew, LineStart: 1, Commit: end1, Body: "  "},
	} {
		if _, err := w.svc.AddComment(ctx, bad); !errors.Is(err, review.ErrInvalid) {
			t.Errorf("AddComment(%+v) = %v, want invalid", bad, err)
		}
	}
	if _, err := w.svc.AddComment(ctx, review.NewComment{Task: "task-1", Repo: "api", Path: "a.go", Side: review.SideNew, LineStart: 1,
		Commit: strings.Repeat("ab", 20), Body: "x"}); !errors.Is(err, review.ErrNotFound) {
		t.Fatalf("a commit the shadow lacks: %v", err)
	}

	res, err := w.svc.Decide(ctx, review.DecideRequest{Task: "t1abc", Person: "ann", Verdict: review.VerdictChangesRequested, Note: "Close, two things."})
	if err != nil {
		t.Fatal(err)
	}
	want := "Review round 1 requested changes with 3 inline comments.\n" +
		"\nClose, two things.\n" +
		"\n## a.go\n" +
		"\nLines 3-5:\n```\n3 | func A() int {\n4 | \treturn 2\n5 | }\n```\n> Return the count,\n> not a constant.\n" +
		"\nLine 11:\n```\n11 | func D() {}\n```\n> Name D better.\n" +
		"\n## b.go\n" +
		"\nThe whole file:\n> Split this file.\n" +
		"\nAddress every point, then end your turn."
	if len(w.delivery.decisions) != 1 || w.delivery.decisions[0].Text != want || res.Prompt != want || w.delivery.decisions[0].TaskID != "task-1" {
		t.Fatalf("request changes:\n%s\nwant:\n%s", res.Prompt, want)
	}
	if res.Round.Round != 1 || res.CommentsSent != 3 || res.Delivered != review.ViaTurn || len(res.Round.Heads) != 1 || res.Round.Heads[0].Commit != end1 {
		t.Fatalf("decision %+v", res)
	}
	// Deterministic: the same comments in another order compile the same.
	all, _ := w.svc.Comments(ctx, "task-1", "")
	quotes := map[string][]string{ret.ID: {"3 | func A() int {"}}
	shuffled := slices.Clone(all)
	slices.Reverse(shuffled)
	if review.Compile(2, "s", all, quotes) != review.Compile(2, "s", shuffled, quotes) {
		t.Fatal("Compile depends on the comments' order")
	}
	for _, c := range all {
		if c.Status != review.CommentSent || c.SentRound != 1 {
			t.Fatalf("comment after sending %+v", c)
		}
	}
	// Without a note and without open comments there is nothing to send.
	if _, err := w.svc.Decide(ctx, review.DecideRequest{Task: "task-1", Verdict: review.VerdictChangesRequested}); !errors.Is(err, review.ErrInvalid) {
		t.Fatalf("empty request changes: %v", err)
	}

	// Round 2: the agent changes A's body (lines 3-5), not D, not b.go.
	end2 := w.turn(t, map[string]string{"a.go": "package a\n\nfunc A(s string) int {\n\treturn len(s)\n}\n\nfunc B() {}\n\nfunc C() {}\n\nfunc D() {}\n"})
	ev := snapshot.TurnSnapshotted{ChatID: "chat-1", IssueID: "issue-1", Seq: 2, RepoID: "repo-1", Repo: "api", After: end2}
	for range 2 { // at least once: a repeat changes nothing
		if err := w.svc.OnTurnSnapshotted(ctx, events.Meta{ID: 1}, ev); err != nil {
			t.Fatal(err)
		}
	}
	byID := map[string]review.CommentStatus{}
	all, _ = w.svc.Comments(ctx, "task-1", "")
	for _, c := range all {
		byID[c.ID] = c.Status
	}
	if byID[ret.ID] != review.CommentOutdated || byID[late.ID] != review.CommentSent || byID[file.ID] != review.CommentSent {
		t.Fatalf("after round 2: ret %s late %s file %s", byID[ret.ID], byID[late.ID], byID[file.ID])
	}
	// A person resolves one and edits nothing that is not open.
	resolved := review.CommentResolved
	if c, err := w.svc.UpdateComment(ctx, late.SID, review.CommentPatch{Status: &resolved}); err != nil || c.Status != review.CommentResolved {
		t.Fatalf("resolve %+v %v", c, err)
	}
	body := "new"
	if _, err := w.svc.UpdateComment(ctx, file.ID, review.CommentPatch{Body: &body}); !errors.Is(err, review.ErrConflict) {
		t.Fatalf("edit a sent comment: %v", err)
	}
	// The review's view counts them; the diff counts them per file.
	v, err := w.svc.Get(ctx, "task-1")
	if err != nil || v.Comments != (review.CommentCounts{Sent: 1, Resolved: 1, Outdated: 1}) || v.NextRound != 2 || v.LastVerdict == nil {
		t.Fatalf("view %+v %v", v, err)
	}
	d, _ := w.svc.Diff(ctx, review.DiffQuery{Task: "task-1", Scope: review.ScopeMergeBase, Reviewer: "ann"})
	if c := fileOf(t, d, "a.go").Comments; c.Outdated != 1 || c.Resolved != 1 {
		t.Fatalf("a.go comment counts %+v", c)
	}
	// Since the verdict: only what round 2 changed.
	d, _ = w.svc.Diff(ctx, review.DiffQuery{Task: "task-1", Scope: review.ScopeSinceVerdict})
	if d.Repos[0].From != end1 || d.Repos[0].To != end2 || len(d.Repos[0].Files) != 1 {
		t.Fatalf("since the verdict %+v", d.Repos[0])
	}
}

func TestParseGuideAndVerdict(t *testing.T) {
	t.Parallel()
	reply := "CHANGES: handle nil\n- and empty input\n\n```json\n" +
		`{"summary": "Two parts.", "sections": [` +
		`{"title": "The parser", "rationale": "Start here.", "refs": [{"path": "parse.go", "start": 10, "end": 4}, {"repo": "web", "path": "x.ts", "start": 1, "end": 2}, {"path": "../etc/passwd"}]},` +
		`{"title": "", "rationale": "dropped"},` +
		`{"title": "Tests", "rationale": "Then these.", "refs": [{"repo": "api", "path": "parse_test.go", "start": 0, "end": 0}]}]}` +
		"\n```\n"
	summary, sections, structured := review.ParseGuide(reply, []string{"api"})
	if !structured || summary != "Two parts." || len(sections) != 2 {
		t.Fatalf("guide %q %+v %v", summary, sections, structured)
	}
	if got := sections[0].Refs; len(got) != 1 || got[0] != (review.Ref{Repo: "api", Path: "parse.go", Start: 10, End: 10}) {
		t.Fatalf("refs %+v", got)
	}
	approve, notes := review.ParseVerdict(reply)
	if approve || notes != "handle nil\n- and empty input" {
		t.Fatalf("verdict %v %q", approve, notes)
	}
	// No valid guide block: the plain answer is the guide.
	summary, sections, structured = review.ParseGuide("APPROVE\nThe parser is fine.\n```json\n{\"sections\": []}\n```", nil)
	if structured || summary != "The parser is fine." || len(sections) != 0 {
		t.Fatalf("fallback %q %+v %v", summary, sections, structured)
	}
	for _, tc := range []struct {
		in      string
		approve bool
		notes   string
	}{
		{"APPROVE\nLooks good.", true, ""},
		{"**APPROVE**", true, ""},
		{"**CHANGES**: fix it", false, "fix it"},
		{"I think it's mostly fine", false, "I think it's mostly fine"},
	} {
		if a, n := review.ParseVerdict(tc.in); a != tc.approve || n != tc.notes {
			t.Errorf("ParseVerdict(%q) = %v %q, want %v %q", tc.in, a, n, tc.approve, tc.notes)
		}
	}
}

// A cross-review round is a row: a hub that restarts while the reviewer works finds the
// reviewer's answer at start and acts on it once. Round 2 explains what changed since
// round 1's verdict. A reviewer whose chat is gone fails the round; the run completes.
func TestCrossReviewSurvivesARestart(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	end1 := w.turn(t, map[string]string{"a.go": "package a\n\nfunc A() int {\n\treturn 2\n}\n\nfunc B() {}\n", "b.go": "package a\n"})
	dig := &protocol.RunDigest{Summary: "did it"}
	if !w.svc.StartCrossReview(ctx, review.Run{IssueID: "issue-1", AuthorChatID: "chat-1", TaskID: "task-1", Digest: dig, Summary: "Done."}) {
		t.Fatal("the cross-review did not start")
	}
	p1 := w.reviewers.prompts["rv-1"]
	if !strings.Contains(p1, "You are reviewing someone else's change") || !strings.Contains(p1, "Repo api (the whole change") ||
		!strings.Contains(p1, "  added b.go +1 -0") || !strings.Contains(p1, "- Counts words") || !strings.Contains(p1, "```diff") {
		t.Fatalf("round 1 prompt:\n%s", p1)
	}
	// The hub restarts; meanwhile the reviewer answered.
	w.reviewers.answer("rv-1", "CHANGES: return the count\n```json\n"+`{"summary":"s","sections":[{"title":"A","rationale":"r","refs":[{"path":"a.go","start":3,"end":5}]}]}`+"\n```")
	w.open(t)
	if err := w.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.Reconcile(ctx); err != nil { // a second pass finds nothing pending
		t.Fatal(err)
	}
	if len(w.runs.turns) != 1 || !strings.Contains(w.runs.turns[0], "requested changes (round 1/2)") || !strings.Contains(w.runs.turns[0], "return the count") ||
		strings.Contains(w.runs.turns[0], "sections") || len(w.runs.completed) != 0 {
		t.Fatalf("after reconcile: %+v", w.runs)
	}
	v, _ := w.svc.Get(ctx, "task-1")
	if len(v.Rounds) != 1 || v.Rounds[0].Verdict != review.VerdictChangesRequested || v.Rounds[0].Reviewer != review.ReviewerAgent ||
		v.Rounds[0].Heads[0].Commit != end1 || v.Guide == nil || v.Guide.State != review.GuideReady || !v.Guide.Structured ||
		v.Guide.Sections[0].Refs[0].Repo != "api" {
		t.Fatalf("round 1 %+v guide %+v", v.Rounds, v.Guide)
	}

	// Round 2: the author's next turn; the reviewer approves (processed from its turn's end).
	end2 := w.turn(t, map[string]string{"a.go": "package a\n\nfunc A(s string) int {\n\treturn len(s)\n}\n\nfunc B() {}\n"})
	if !w.svc.StartCrossReview(ctx, review.Run{IssueID: "issue-1", AuthorChatID: "chat-1", TaskID: "task-1", Digest: dig}) {
		t.Fatal("round 2 did not start")
	}
	p2 := w.reviewers.prompts["rv-2"]
	if !strings.Contains(p2, "This is review round 2") || !strings.Contains(p2, "Repo api (what changed since the last verdict, "+end1[:12]+".."+end2[:12]) ||
		!strings.Contains(p2, "  modified a.go") || strings.Contains(p2, "b.go") || !strings.Contains(p2, "return the count") {
		t.Fatalf("round 2 prompt:\n%s", p2)
	}
	w.reviewers.answer("rv-2", "APPROVE\nGood.")
	w.svc.ReviewerDone(ctx, "rv-2", false)
	w.svc.ReviewerDone(ctx, "rv-2", false) // a repeat does nothing
	if len(w.runs.completed) != 1 || w.runs.completed[0].Digest == nil || w.runs.completed[0].Digest.Summary != "did it" {
		t.Fatalf("completed %+v", w.runs.completed)
	}
	v, _ = w.svc.Get(ctx, "task-1")
	if len(v.Rounds) != 2 || v.Rounds[1].Verdict != review.VerdictApproved || !v.Guide.SinceVerdict || v.Guide.Ranges[0].From != end1 || v.Guide.Structured {
		t.Fatalf("round 2 %+v guide %+v", v.Rounds, v.Guide)
	}

	// Round 3: the reviewer's chat is deleted while the hub is down.
	if !w.svc.StartCrossReview(ctx, review.Run{IssueID: "issue-1", AuthorChatID: "chat-1", TaskID: "task-1"}) {
		t.Fatal("round 3 did not start")
	}
	w.reviewers.mu.Lock()
	delete(w.reviewers.states, "rv-3")
	w.reviewers.mu.Unlock()
	w.open(t)
	if err := w.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	v, _ = w.svc.Get(ctx, "task-1")
	if len(w.runs.completed) != 2 || v.Rounds[2].Verdict != review.VerdictFailed || v.Pending != nil || v.Guide.State != review.GuideFailed {
		t.Fatalf("round 3 %+v guide %+v runs %+v", v.Rounds, v.Guide, w.runs)
	}
	// No reviewer at all: the round fails at once and the caller completes the run.
	w.reviewers.refuse = review.ErrUnavailable
	if w.svc.StartCrossReview(ctx, review.Run{IssueID: "issue-1", AuthorChatID: "chat-1", TaskID: "task-1"}) {
		t.Fatal("a cross-review started without a reviewer")
	}
	if comments := w.runs.comments; len(comments) != 3 || !strings.HasPrefix(comments[0], "review:codex: Cross-review (codex) requested changes.") {
		t.Fatalf("verdict comments %q", comments)
	}
}

// A person's guide request, cross-review or not, explains what changed since the last
// verdict; one being written is not asked for twice.
func TestGenerateGuideSinceTheVerdict(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	end1 := w.turn(t, map[string]string{"b.go": "package a\n"})
	if _, err := w.svc.Decide(ctx, review.DecideRequest{Task: "task-1", Person: "ann", Verdict: review.VerdictChangesRequested, Note: "More."}); err != nil {
		t.Fatal(err)
	}
	w.turn(t, map[string]string{"c.go": "package a\n"})
	g, err := w.svc.Generate(ctx, "task-1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.svc.Generate(ctx, "task-1")
	if err != nil || again.ID != g.ID || g.State != review.GuidePending || g.Source != review.GuideOnDemand || !g.SinceVerdict || g.Ranges[0].From != end1 {
		t.Fatalf("guide %+v again %+v %v", g, again, err)
	}
	p := w.reviewers.prompts[g.ReviewerChatID]
	if !strings.Contains(p, "Change Guide") || !strings.Contains(p, "  added c.go") || strings.Contains(p, "b.go") || strings.Contains(p, "APPROVE") ||
		!strings.Contains(p, "In round 1 a person requested changes:\nMore.") {
		t.Fatalf("guide prompt:\n%s", p)
	}
	w.reviewers.answer(g.ReviewerChatID, "```json\n"+`{"summary":"c.go is new","sections":[{"title":"The new file","rationale":"r","refs":[{"path":"c.go","start":1,"end":1}]}]}`+"\n```")
	w.svc.ReviewerDone(ctx, g.ReviewerChatID, false)
	v, _ := w.svc.Get(ctx, "task-1")
	if v.Guide == nil || v.Guide.ID != g.ID || v.Guide.State != review.GuideReady || v.Guide.Summary != "c.go is new" || len(v.Rounds) != 1 ||
		len(w.runs.completed)+len(w.runs.turns) != 0 || !slices.Contains(w.reviewers.closed, g.ReviewerChatID) {
		t.Fatalf("after the guide: %+v %+v", v.Guide, v.Rounds)
	}
	// Approve: the person's round 2.
	res, err := w.svc.Decide(ctx, review.DecideRequest{Task: "task-1", Person: "ann", Verdict: review.VerdictApproved})
	if err != nil || res.Round.Round != 2 || res.Round.Verdict != review.VerdictApproved || cmp.Or(res.Delivered, "none") != "none" {
		t.Fatalf("approve %+v %v", res, err)
	}
	if _, err := w.svc.Decide(ctx, review.DecideRequest{Task: "nope", Verdict: review.VerdictApproved}); !errors.Is(err, review.ErrNotFound) {
		t.Fatalf("unknown task: %v", err)
	}
	if _, err := w.svc.Decide(ctx, review.DecideRequest{Task: "task-1", Verdict: "merge"}); !errors.Is(err, review.ErrInvalid) {
		t.Fatalf("bad verdict: %v", err)
	}
}
