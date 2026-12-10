package providers

import (
	"slices"
	"testing"
)

// Every agent Syre runs has a place in the popularity order, once.
func TestPopularityNamesEveryAgentOnce(t *testing.T) {
	got := slices.Clone(popularity)
	slices.Sort(got)
	want := All()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("popularity names %v, the agents are %v", got, want)
	}
	if PopularityRank("claude") != 0 || PopularityRank("nope") != len(popularity) {
		t.Fatalf("ranks: claude %d, unknown %d", PopularityRank("claude"), PopularityRank("nope"))
	}
}
