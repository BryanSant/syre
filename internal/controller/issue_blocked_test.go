package controller

import (
	"context"
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// The bus marks an issue blocked by its own unfinished blockers, not by edges between
// other issues, and a caller limited to one project sees only that project's issues.
func TestIssueBusBlockedAndProjectScope(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	if err := th.st.CreateProject(ctx, store.Project{ID: "proj-b", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	mk := func(project, title string, status store.IssueStatus) store.Issue {
		tk, err := th.st.CreateIssue(ctx, store.Issue{ProjectID: project, Kind: store.IssueKindFeature, Title: title, Status: status})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	open := mk(store.DefaultProjectID, "Open blocker", store.IssueStatusReady)
	done := mk(store.DefaultProjectID, "Done blocker", store.IssueStatusDone)
	waits := mk(store.DefaultProjectID, "Waits", store.IssueStatusReady)
	free := mk(store.DefaultProjectID, "Free", store.IssueStatusReady)
	mk("proj-b", "Elsewhere", store.IssueStatusReady)
	if err := th.st.AddIssueEdge(ctx, waits.ID, open.ID); err != nil {
		t.Fatal(err)
	}
	if err := th.st.AddIssueEdge(ctx, free.ID, done.ID); err != nil {
		t.Fatal(err)
	}

	titles := func(c IssueCaller, query string) []string {
		t.Helper()
		out, err := th.h.IssueSearch(ctx, c, IssueSearchIn{Query: query, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range out.Issues {
			got = append(got, s.Title)
		}
		slices.Sort(got)
		return got
	}
	op := IssueCaller{Actor: "user/op", IsOperator: true}
	if got := titles(op, "is:blocked"); !slices.Equal(got, []string{"Waits"}) {
		t.Errorf("is:blocked = %v, want [Waits]", got)
	}
	if got := titles(op, ""); !slices.Equal(got, []string{"Elsewhere", "Free", "Open blocker", "Waits"}) {
		t.Errorf("open issues = %v", got)
	}
	scoped := IssueCaller{Actor: "agent/x", AllowedProjects: []string{"proj-b"}}
	if got := titles(scoped, ""); !slices.Equal(got, []string{"Elsewhere"}) {
		t.Errorf("scoped search = %v, want [Elsewhere]", got)
	}

	// Close every unblocked candidate: issue_next then has nothing to offer.
	for _, tk := range []store.Issue{open, free} {
		tk.Status = store.IssueStatusCanceled
		if _, err := th.st.UpdateIssue(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	noClaim := false
	if next, err := th.h.IssueNext(ctx, op, IssueNextIn{Project: store.DefaultProjectID, Claim: &noClaim}); issueErrCode(err) != ErrCodeNoCandidates {
		t.Errorf("issue_next = %+v, %v; want no candidates (Waits is blocked)", next, err)
	}
}
