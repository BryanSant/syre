package controller

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store"
)

// With cross_review on, a passing run goes to a reviewer; changes requested go back to
// the author, and the second review approves, so the issue ends in review. The rounds are
// the review domain's: two agent rounds, the second's guide explaining the change since the
// first verdict.
func TestCrossReviewChangesThenApproveEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh verify commands")
	}
	cs := newChatServer(t)
	ctx := context.Background()
	workdirRoot := t.TempDir()
	repoOrigin := filepath.Join(t.TempDir(), "app-origin")
	initTestGitRepo(t, repoOrigin, "main")
	_, stop := startIssueTestDaemon(t, cs, workdirRoot)
	defer stop()

	on := true
	if err := cs.st.CreateProject(ctx, store.Project{Name: "Reviewed", Autopilot: true, Autonomy: store.AutonomyPolicy{CrossReview: &on}}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: repoOrigin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Reviewed change mock_review_changes",
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		Acceptance: []store.AcceptanceItem{{Text: "The reviewer's marker file exists"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID, BaseBranch: "main", TargetBranch: "feat/reviewed"}); err != nil {
		t.Fatal(err)
	}
	cs.h.SchedulePending(ctx)

	deadline := time.Now().Add(20 * time.Second)
	for {
		cur, _ := cs.st.GetIssue(ctx, tk.ID)
		if cur.Status == store.IssueStatusReview {
			break
		}
		if time.Now().After(deadline) {
			comments, _ := cs.st.ListIssueComments(ctx, tk.ID)
			t.Fatalf("issue status %s, want review; comments: %+v", cur.Status, comments)
		}
		time.Sleep(50 * time.Millisecond)
	}
	comments, _ := cs.st.ListIssueComments(ctx, tk.ID)
	var verdicts []string
	for _, c := range comments {
		if strings.HasPrefix(c.Author, "review:") {
			verdicts = append(verdicts, c.Body)
		}
	}
	if len(verdicts) != 2 || !strings.Contains(verdicts[0], "requested changes") || !strings.Contains(verdicts[1], "approved") {
		t.Fatalf("review verdicts = %q, want changes then approval", verdicts)
	}
	// The rounds are the review domain's rows; round 2's guide walks what changed since
	// round 1's verdict.
	tasks, err := cs.st.ListTasksByIssue(ctx, tk.ID)
	if err != nil || len(tasks) == 0 {
		t.Fatalf("tasks %+v %v", tasks, err)
	}
	v, err := cs.h.mods.reviews.Get(ctx, tasks[0].ID)
	if err != nil || len(v.Rounds) != 2 || v.Rounds[0].Reviewer != review.ReviewerAgent || v.Rounds[0].Verdict != review.VerdictChangesRequested ||
		v.Rounds[1].Verdict != review.VerdictApproved || v.Pending != nil {
		t.Fatalf("rounds %+v %v", v.Rounds, err)
	}
	if g := v.Guide; g == nil || g.State != review.GuideReady || !g.SinceVerdict || len(g.Sections) != 1 || len(g.Sections[0].Refs) != 1 ||
		g.Sections[0].Refs[0].Path != "review_fixed.ok" {
		t.Fatalf("round 2 guide %+v", v.Guide)
	}
}
