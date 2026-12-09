package controller

import (
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestIssueQueryNegatesEveryField(t *testing.T) {
	projs := map[string]store.Project{"p1": {ID: "p1", Name: "syre"}, "p2": {ID: "p2", Name: "other"}}
	epic := store.Issue{ID: "e1", Kind: store.IssueKindEpic, ProjectID: "p1"}
	byID := map[string]store.Issue{"e1": epic}
	issues := map[string]store.Issue{
		"done-bug":    {ID: "a", ProjectID: "p1", Kind: store.IssueKindBug, Status: store.IssueStatusDone, Priority: "P0", Labels: []string{"wip"}, ParentID: "e1"},
		"ready-feat":  {ID: "b", ProjectID: "p1", Kind: store.IssueKindFeature, Status: store.IssueStatusReady, Priority: "P2", Assignee: "agent/claude"},
		"other-ready": {ID: "c", ProjectID: "p2", Kind: store.IssueKindFeature, Status: store.IssueStatusReady, Priority: "P1", Lease: &store.IssueLease{}},
	}
	cases := []struct {
		query string
		want  []string
	}{
		{"-status:done", []string{"ready-feat", "other-ready"}},
		{"status:done", []string{"done-bug"}},
		{"-kind:bug", []string{"ready-feat", "other-ready"}},
		{"-project:other", []string{"done-bug", "ready-feat"}},
		{"-priority:P0,P1", []string{"ready-feat"}},
		{"-label:wip", []string{"ready-feat", "other-ready"}},
		{"-assignee:agent/*", []string{"done-bug", "other-ready"}},
		{"-epic:e1", []string{"ready-feat", "other-ready"}},
		{"-is:claimed", []string{"done-bug", "ready-feat"}},
		{"is:closed", []string{"done-bug"}},
		{"-is:all", []string{"done-bug", "ready-feat", "other-ready"}},
		{"kind:feature -project:syre", []string{"other-ready"}},
	}
	for _, c := range cases {
		pq := parseIssueQuery(c.query)
		var got []string
		for _, name := range []string{"done-bug", "ready-feat", "other-ready"} {
			if matchesIssueQuery(issues[name], pq, false, byID, projs) {
				got = append(got, name)
			}
		}
		if len(got) != len(c.want) {
			t.Errorf("%q matched %v, want %v", c.query, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%q matched %v, want %v", c.query, got, c.want)
				break
			}
		}
	}
	if pq := parseIssueQuery("-status:done"); pq.explicitStatus {
		t.Error("-status:done counts as asking for a status, so closed issues would be listed")
	}
}
