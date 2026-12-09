package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil/gittest"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
)

// The D2 exit criterion (docs/design/review.md): an issue is worked by the mock agent on a
// real syred. Its review shows the diff from the hub's shadow repo with the machine
// offline; inline comments and Request changes reach the issue's own chat as one turn;
// the second turn outdates the comment whose lines it changed and makes the changed file
// unseen again; a guide of round 2 explains what changed since the verdict; Approve
// delivers the work.
func TestReviewEndToEnd(t *testing.T) {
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
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Reviewed", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	proj, err := cs.h.resolveProject(ctx, "Reviewed")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "api", RemoteURL: origin, DefaultBranch: "main",
		DeliveryMode: store.DeliveryModeDirect}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	rootA, stateA := t.TempDir(), t.TempDir()
	stopA := startSnapshotDaemon(t, cs, "w-a", rootA, stateA)

	// Turn 1: the issue's run writes two files (the objective is one line of the prompt,
	// each acceptance item another).
	tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Write notes",
		Body: "mock_write notes.md turn one", Acceptance: []store.AcceptanceItem{{Text: "mock_write keep.txt keep"}}, Status: store.IssueStatusReady,
		Hints: store.IssueHints{Agent: "mock", Machine: "w-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID}); err != nil {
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
	if v.Subject.Kind != review.SubjectIssue || v.Subject.ID != tk.ID || v.Subject.ChatID == "" || v.NextRound != 1 || len(v.Subject.Repos) != 1 {
		t.Fatalf("review %+v", v)
	}
	author := v.Subject.ChatID

	// The machine goes away: the review reads the hub's shadow repo.
	stopA()
	waitFor(t, 10*time.Second, "w-a gone", func() bool { return !cs.h.IsWorkerConnected("w-a") })
	diff := func(scope string) review.DiffView {
		var d review.DiffView
		if err := json.Unmarshal(rest(http.MethodGet, "/api/tasks/"+task+"/review/diff?scope="+scope, nil, http.StatusOK), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	entry := func(d review.DiffView, path string) review.FileEntry {
		t.Helper()
		for _, f := range d.Repos[0].Files {
			if f.Path == path {
				return f
			}
		}
		t.Fatalf("no %s in %+v", path, d.Repos[0])
		return review.FileEntry{}
	}
	d := diff("merge_base")
	if len(d.Repos) != 1 || d.Repos[0].To != head1 || len(d.Repos[0].Files) != 2 || d.Repos[0].SeenFiles != 0 {
		t.Fatalf("diff %+v", d)
	}
	var f review.FileResult
	_ = json.Unmarshal(rest(http.MethodGet, "/api/tasks/"+task+"/review/file?scope=merge_base&path=notes.md", nil, http.StatusOK), &f)
	if f.File.After.Text != "turn one\n" || f.File.Before.Exists {
		t.Fatalf("file %+v", f)
	}
	var marked map[string]int
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review/seen/all", map[string]any{"scope": "merge_base"}, http.StatusOK), &marked)
	if marked["marked"] != 2 || diff("merge_base").Repos[0].SeenFiles != 2 {
		t.Fatalf("marked %v", marked)
	}
	var line, whole review.Comment
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review/comments", map[string]any{"repo": "api", "path": "notes.md", "side": "new",
		"line_start": 1, "line_end": 1, "commit": head1, "body": "Say turn two.\nmock_write notes.md turn two"}, http.StatusCreated), &line)
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review/comments", map[string]any{"repo": "api", "path": "keep.txt", "side": "file",
		"commit": head1, "body": "Keep this one as it is."}, http.StatusCreated), &whole)
	if !strings.HasPrefix(line.SID, "rc") || line.Status != review.CommentOpen || view().Comments.Open != 2 {
		t.Fatalf("comment %+v", line)
	}

	// Request changes, with the machine back: one turn of the issue's own chat.
	startSnapshotDaemon(t, cs, "w-a", rootA, stateA)
	var dec review.DecisionView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review", map[string]any{"decision": "changes_requested", "note": "Two notes."}, http.StatusOK), &dec)
	if dec.Delivered != review.ViaTurn || dec.CommentsSent != 2 || dec.Round.Round != 1 || dec.Round.Heads[0].Commit != head1 ||
		!strings.Contains(dec.Prompt, "1 | turn one") || !strings.Contains(dec.Prompt, "> mock_write notes.md turn two") {
		t.Fatalf("decision %+v", dec)
	}
	var head2 string
	waitFor(t, 60*time.Second, "turn 2 on the hub and the issue back in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		if err != nil || cur.Status != store.IssueStatusReview {
			return false
		}
		v = view()
		head2 = v.Heads[0].Commit
		return head2 != head1
	})
	if chats := cs.h.authorChats(ctx, tk.ID); len(chats) != 1 || chats[0].ID != author {
		t.Fatalf("the issue's chats %+v, want only %s", chats, author)
	}
	evs, _ := cs.st.ListChatEvents(ctx, author, 0, 1000)
	var prompts []string
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if e.Kind == protocol.EventUserMessage && json.Unmarshal([]byte(e.JSON), &ev) == nil {
			prompts = append(prompts, ev.Text)
		}
	}
	if len(prompts) != 2 || !strings.Contains(prompts[1], "Review round 1 requested changes with 2 inline comments.") ||
		!strings.Contains(prompts[1], "Keep this one as it is.") {
		t.Fatalf("the chat's prompts %q", prompts)
	}

	// Round 2 changed notes.md: its comment is outdated and it is unseen again; keep.txt is
	// as it was: its comment stays sent and it stays seen.
	// (The chat was dormant: syred restarted. Its reopened turn worked in the same
	// checkout, so keep.txt is still there.)
	flushEvents(t, cs.testHub)
	var list struct {
		Comments []review.Comment `json:"comments"`
	}
	_ = json.Unmarshal(rest(http.MethodGet, "/api/tasks/"+task+"/review/comments", nil, http.StatusOK), &list)
	status := map[string]review.CommentStatus{}
	for _, c := range list.Comments {
		status[c.ID] = c.Status
	}
	if status[line.ID] != review.CommentOutdated || status[whole.ID] != review.CommentSent {
		t.Fatalf("comments after round 2: notes.md %s, keep.txt %s", status[line.ID], status[whole.ID])
	}
	d = diff("merge_base")
	if n, k := entry(d, "notes.md"), entry(d, "keep.txt"); n.Seen || n.SeenCommit != head1 || !k.Seen {
		t.Fatalf("seen after round 2: notes %+v keep %+v", n, k)
	}
	if d = diff("since_verdict"); d.Repos[0].From != head1 || len(d.Repos[0].Files) != 1 {
		t.Fatalf("since the verdict %+v", d.Repos[0])
	}

	// A guide of round 2: what changed since the verdict.
	var g review.Guide
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review/guide", nil, http.StatusAccepted), &g)
	if g.State != review.GuidePending || !g.SinceVerdict || g.Round != 2 {
		t.Fatalf("guide %+v", g)
	}
	waitFor(t, 60*time.Second, "the guide", func() bool {
		v = view()
		return v.Guide != nil && v.Guide.ID == g.ID && v.Guide.State != review.GuidePending
	})
	if gd := v.Guide; gd.State != review.GuideReady || !gd.Structured || len(gd.Sections) != 1 || gd.Sections[0].Title != "What changed in api since the last verdict" ||
		len(gd.Sections[0].Refs) != 1 || gd.Sections[0].Refs[0].Path != "notes.md" {
		t.Fatalf("guide %+v", v.Guide)
	}

	// CI of the head: no pipeline run, no forge for a local remote.
	var ci review.CIView
	_ = json.Unmarshal(rest(http.MethodGet, "/api/tasks/"+task+"/review/ci", nil, http.StatusOK), &ci)
	if len(ci.Repos) != 1 || ci.Repos[0].Head == "" || ci.Repos[0].Pipeline != nil {
		t.Fatalf("ci %+v", ci)
	}

	// Approve delivers: direct delivery commits what the run left uncommitted in Syre's
	// checkout (the machine's git identity; a CI runner has none) and merges it into
	// origin's main.
	checkout := gitutil.CheckoutPath(rootA, tk.SID, "api")
	if st := gittest.Run(t, checkout, "status", "--porcelain"); st == "" {
		t.Fatal("the run left nothing uncommitted to deliver")
	}
	gittest.Run(t, checkout, "config", "user.name", "Machine")
	gittest.Run(t, checkout, "config", "user.email", "machine@example.com")
	var approved review.DecisionView
	_ = json.Unmarshal(rest(http.MethodPost, "/api/tasks/"+task+"/review", map[string]any{"decision": "approved"}, http.StatusOK), &approved)
	rec, _ := approved.Review.(map[string]any)
	if approved.Round.Round != 2 || approved.Round.Verdict != review.VerdictApproved || rec["delivery_status"] != string(store.DeliveryStatusDelivered) {
		t.Fatalf("approve %+v", approved)
	}
	if got := gittest.Run(t, origin, "show", "main:notes.md"); got != "turn two" {
		t.Fatalf("origin's notes.md %q", got)
	}
	if st := gittest.Run(t, checkout, "status", "--porcelain"); st != "" {
		t.Fatalf("the checkout after delivery:\n%s", st)
	}
	// The checkout's source (the machine's clone of the repo) has origin's new main
	// through syre-local, without a fetch.
	if got, want := gittest.Run(t, gitutil.CloneDir(rootA, repos[0].ID), "rev-parse", "refs/remotes/origin/main"), gittest.Run(t, origin, "rev-parse", "main"); got != want {
		t.Fatalf("the clone's origin/main %s, origin's main %s", got, want)
	}
	if v = view(); len(v.Rounds) != 2 || v.LastVerdict == nil || v.LastVerdict.Verdict != review.VerdictApproved {
		t.Fatalf("rounds %+v", v.Rounds)
	}
}
