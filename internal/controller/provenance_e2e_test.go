package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
)

// The D5 exit criterion (docs/design/provenance.md): an issue is worked in two turns by
// the mock agent on a real syred, then delivered by a direct squash merge that carries
// Syre's trailers. The hub fetches the merged commit from the machine through the
// snapshot pull path and records which turn wrote each line: a line turn 2 wrote blames
// to the issue, its chat and turn 2, exactly, with the review comment that asked for it
// (written on turn 1's line, sent by round 1's Request changes). After the remote's
// history is squashed outside Syre, the same line still finds turn 2, by its
// fingerprint, and says so.
func TestProvenanceEndToEnd(t *testing.T) {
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

	origin := filepath.Join(t.TempDir(), "api.git")
	gittest.Run(t, t.TempDir(), "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(t.TempDir(), "seed")
	gittest.Run(t, t.TempDir(), "clone", "-q", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "init")
	gittest.Run(t, seed, "push", "-q", "origin", "HEAD:main")

	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Blamed", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	proj, err := cs.h.resolveProject(ctx, "Blamed")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: origin, DefaultBranch: "main",
		DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	repoID := repos[0].ID
	rootA, stateA := t.TempDir(), t.TempDir()
	startSnapshotDaemon(t, cs, "w-a", rootA, stateA)

	// Turn 1 writes notes.md and keep.txt.
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Write notes",
		Body: "mock_write notes.md turn one", Acceptance: []store.AcceptanceItem{{Text: "mock_write keep.txt keep"}}, Status: store.IssueStatusReady,
		Hints: store.IssueHints{Agent: "mock", Machine: "w-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoID}); err != nil {
		t.Fatal(err)
	}
	cs.h.kickScheduler()
	waitFor(t, 60*time.Second, "the issue in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		return err == nil && cur.Status == store.IssueStatusReview
	})
	tasks, err := cs.st.ListTasksByIssue(ctx, tk.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks %+v %v", tasks, err)
	}
	task := tasks[0].SID
	view := func() review.View {
		var v review.View
		if err := json.Unmarshal(rest(http.MethodGet, "/api/tasks/"+task+"/review", nil, http.StatusOK), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	var v review.View
	waitFor(t, 30*time.Second, "turn 1 on the hub", func() bool {
		v = view()
		return len(v.Heads) == 1 && v.Heads[0].Commit != ""
	})
	head1 := v.Heads[0].Commit
	author, err := cs.st.GetChatSession(ctx, v.Subject.ChatID)
	if err != nil {
		t.Fatal(err)
	}

	// A person comments on turn 1's notes.md:1; turn 2 rewrites notes.md (Request changes,
	// with the comment, reaches the issue's chat as its next turn).
	var comment review.Comment
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review/comments", map[string]any{"repo": "api", "path": "notes.md", "side": "new",
		"line_start": 1, "line_end": 1, "commit": head1, "body": "Say which turn wrote this."}, http.StatusCreated), &comment)
	rest(http.MethodPost, "/api/tasks/"+task+"/review", map[string]any{"decision": "changes_requested", "note": "mock_write notes.md turn two"}, http.StatusOK)
	waitFor(t, 60*time.Second, "turn 2 on the hub and the issue back in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		if err != nil || cur.Status != store.IssueStatusReview {
			return false
		}
		v = view()
		return len(v.Heads) == 1 && v.Heads[0].Commit != head1
	})

	// Approve: delivery commits what the run left uncommitted in Syre's checkout (the
	// machine's identity; a CI runner has none), and the squash merge lands in origin's
	// main. Both commits carry the trailers.
	checkout := gitutil.CheckoutPath(rootA, tk.SID, "api")
	if st := gittest.Run(t, checkout, "status", "--porcelain"); st == "" {
		t.Fatal("the run left nothing uncommitted to deliver")
	}
	gittest.Run(t, checkout, "config", "user.name", "Machine")
	gittest.Run(t, checkout, "config", "user.email", "machine@example.com")
	var approved review.DecisionView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &approved)
	if rec, _ := approved.Review.(map[string]any); rec["delivery_status"] != string(store.DeliveryStatusDelivered) {
		t.Fatalf("approve %+v", approved)
	}
	merged := gittest.Run(t, origin, "rev-parse", "main")
	msg := gittest.Run(t, origin, "log", "-1", "--format=%B", "main")
	if !strings.Contains(msg, "Syre-Issue: "+tk.SID) || !strings.Contains(msg, "Syre-Chat: "+author.SID) {
		t.Fatalf("the merge's message lacks the trailers:\n%s", msg)
	}
	if auto := gittest.Run(t, checkout, "log", "-1", "--format=%B", "HEAD"); !strings.Contains(auto, "Syre-Issue: "+tk.SID) || !strings.Contains(auto, "Syre-Chat: "+author.SID) {
		t.Fatalf("the auto-commit's message lacks the trailers:\n%s", auto)
	}
	if got := gittest.Run(t, origin, "show", "main:notes.md"); got != "turn two" {
		t.Fatalf("origin's notes.md %q", got)
	}

	// The hub records the merge (fetching its commit from w-a) and blames the line exactly.
	flushEvents(t, cs.testHub)
	blame := func(query url.Values) provenance.LineBlame {
		t.Helper()
		var b provenance.LineBlame
		if err := json.Unmarshal(rest(http.MethodGet, "/api/provenance/repos/"+repoID+"/blame?"+query.Encode(), nil, http.StatusOK), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	var b provenance.LineBlame
	waitFor(t, 60*time.Second, "the merge's provenance", func() bool {
		b = blame(url.Values{"path": {"notes.md"}, "line": {"1"}})
		return b.Confidence == provenance.ConfidenceExact && b.Hunk != nil
	})
	if b.Commit != merged || b.Origin != merged || b.Merge.IssueSID != tk.SID || b.Merge.Source != provenance.SourceCommit ||
		b.Hunk.ChatSID != author.SID || b.Hunk.Seq != 2 || b.Text != "turn two" || !strings.Contains(b.Hunk.Prompt, "mock_write notes.md turn two") {
		t.Fatalf("blame of notes.md:1 %+v (merge %+v, hunk %+v)", b, b.Merge, b.Hunk)
	}
	// The review comment on turn 1's line is on the line turn 2 wrote in its place.
	if len(b.Comments) != 1 {
		t.Fatalf("blame of notes.md:1 has comments %+v", b.Comments)
	}
	if c := b.Comments[0]; c.ID != comment.ID || c.SID != comment.SID || c.Anchor != provenance.AnchorLine || c.Path != "notes.md" || c.LineStart != 1 ||
		c.Start != 1 || c.Round != 1 || c.Author != comment.Author || c.Body != "Say which turn wrote this." ||
		(c.Status != provenance.CommentSent && c.Status != provenance.CommentOutdated) {
		t.Fatalf("the blamed line's comment %+v (written %+v)", c, comment)
	}
	if k := blame(url.Values{"path": {"keep.txt"}, "line": {"1"}, "commit": {merged}}); k.Confidence != provenance.ConfidenceExact || k.Hunk == nil || k.Hunk.Seq != 1 ||
		len(k.Comments) != 0 {
		t.Fatalf("blame of keep.txt:1 %+v", k)
	}
	var fb provenance.FileBlame
	_ = json.Unmarshal(rest(http.MethodGet, "/api/provenance/repos/"+repoID+"/blame-file?path=notes.md&commit="+merged, nil, http.StatusOK), &fb)
	if len(fb.Ranges) != 1 || fb.Ranges[0].Seq != 2 || fb.Ranges[0].Confidence != provenance.ConfidenceExact || fb.Merges[fb.Ranges[0].Merge].IssueSID != tk.SID {
		t.Fatalf("blame of notes.md %+v", fb)
	}
	ins, err := cs.svc.Inspect(ctx, fleetapi.InspectRequest{Kind: protocol.InspectKindBlame, Repo: "api", Path: "notes.md:1"})
	if err != nil || !strings.Contains(ins.Text, "exact") || !strings.Contains(ins.Text, "turn 2") || !strings.Contains(ins.Text, tk.SID) ||
		!strings.Contains(ins.Text, "review r1") || !strings.Contains(ins.Text, "on this line: Say which turn wrote this.") {
		t.Fatalf("inspect kind=blame %+v %v", ins, err)
	}

	// Someone squashes origin's history into one new commit: the hub never saw it. The
	// line, as the asker reads it there, is matched by fingerprint: turn 2, probable.
	squashed := gittest.Run(t, origin, "commit-tree", "main^{tree}", "-m", "squashed history")
	gittest.Run(t, origin, "update-ref", "refs/heads/main", squashed)
	b = blame(url.Values{"path": {"notes.md"}, "line": {"1"}, "commit": {squashed}, "text": {"turn two"}})
	if b.Confidence != provenance.ConfidenceFingerprint || b.Hunk == nil || b.Hunk.Seq != 2 || b.Hunk.ChatSID != author.SID ||
		b.Merge.IssueSID != tk.SID || !strings.Contains(b.Note, "does not have commit") {
		t.Fatalf("blame after the squash %+v", b)
	}
	if len(b.Comments) != 1 || b.Comments[0].ID != comment.ID || b.Comments[0].Anchor != provenance.AnchorHunk {
		t.Fatalf("the squashed line's comments %+v", b.Comments)
	}
}
