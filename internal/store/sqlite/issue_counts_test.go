package sqlite

import (
	"context"
	"maps"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestCountWorkIssuesByStatusLeavesOutContainers(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	if err := st.CreateProject(ctx, store.Project{ID: "proj-2", Name: "Second"}); err != nil {
		t.Fatal(err)
	}
	for _, tk := range []store.Issue{
		{ProjectID: store.DefaultProjectID, Kind: store.IssueKindEpic, Title: "Epic", Status: store.IssueStatusRunning},
		{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "A", Status: store.IssueStatusRunning},
		{ProjectID: store.DefaultProjectID, Kind: store.IssueKindBug, Title: "B", Status: store.IssueStatusRunning},
		{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "C", Status: store.IssueStatusReview},
		{ProjectID: "proj-2", Kind: store.IssueKindFeature, Title: "D", Status: store.IssueStatusReady},
	} {
		if _, err := st.CreateIssue(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.CountWorkIssuesByStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[store.IssueStatus]int{store.IssueStatusRunning: 2, store.IssueStatusReview: 1}; !maps.Equal(got[store.DefaultProjectID], want) {
		t.Errorf("default project = %v, want %v", got[store.DefaultProjectID], want)
	}
	if want := map[store.IssueStatus]int{store.IssueStatusReady: 1}; !maps.Equal(got["proj-2"], want) {
		t.Errorf("proj-2 = %v, want %v", got["proj-2"], want)
	}
}
