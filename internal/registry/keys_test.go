package registry

import (
	"maps"
	"testing"
)

func TestProjectKeys(t *testing.T) {
	all := []Project{
		{ID: "1", SID: "p1", Name: "Billing API"},
		{ID: "2", SID: "p2", Name: "Web"},
		{ID: "3", SID: "p3", Name: "web!"}, // the same key as Web: both use their sid
		{ID: "4", SID: "p4", Name: "☃"},    // no letters or digits
	}
	want := map[string]string{"1": "billing-api", "2": "p2", "3": "p3", "4": "p4"}
	if got := ProjectKeys(all); !maps.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
}
