package store

import (
	"testing"

	"github.com/KanArtist/ka/pkg/kaspec"
)

// The container kinds are ka's: a drift would break the hierarchy rules kaspec applies.
func TestIssueKindsMatchKa(t *testing.T) {
	t.Parallel()
	if IssueKindInitiative != kaspec.KindInitiative || IssueKindEpic != kaspec.KindEpic {
		t.Fatalf("container kinds %q, %q; ka has %q, %q", IssueKindInitiative, IssueKindEpic, kaspec.KindInitiative, kaspec.KindEpic)
	}
	for _, k := range IssueKinds {
		if IsContainerKind(k) != (k == IssueKindInitiative || k == IssueKindEpic) {
			t.Errorf("IsContainerKind(%q) disagrees with ka", k)
		}
	}
}
