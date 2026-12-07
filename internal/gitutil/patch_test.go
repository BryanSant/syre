package gitutil

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// A patch is capped at a line; hunks name the changed ranges of both sides.
func TestSnapshotPatchAndHunks(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	writeSnapFile(t, dir, "a.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n")
	mustRunGit(t, dir, "add", "-A")
	mustRunGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "-m", "a")
	from := mustRunGit(t, dir, "rev-parse", "HEAD")
	writeSnapFile(t, dir, "a.txt", "1\ntwo\n3\n4\n5\n6\n7\n8\n9\n10\n11\n")
	writeSnapFile(t, dir, "b.txt", strings.Repeat("b line\n", 200))
	mustRunGit(t, dir, "add", "-A")
	mustRunGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "-m", "b")
	to := mustRunGit(t, dir, "rev-parse", "HEAD")

	p, cut, err := SnapshotPatch(ctx, dir, from, to, []string{"a.txt"}, 0)
	if err != nil || cut || !strings.Contains(p, "-2\n+two") || strings.Contains(p, "b.txt") {
		t.Fatalf("a.txt patch %q %v %v", p, cut, err)
	}
	p, cut, err = SnapshotPatch(ctx, dir, from, to, nil, 300)
	if err != nil || !cut || len(p) > 300 || !strings.HasSuffix(p, "\n") {
		t.Fatalf("capped patch %d bytes, cut %v, %v", len(p), cut, err)
	}
	if _, _, err := SnapshotPatch(ctx, dir, from, to, []string{"../x"}, 0); err == nil {
		t.Fatal("a bad path was diffed")
	}

	hunks, err := DiffHunks(ctx, dir, from, to, "a.txt")
	want := []Hunk{{OldStart: 2, OldLines: 1, NewStart: 2, NewLines: 1}, {OldStart: 10, OldLines: 0, NewStart: 11, NewLines: 1}}
	if err != nil || !slices.Equal(hunks, want) {
		t.Fatalf("hunks %+v %v", hunks, err)
	}
	for _, c := range []struct {
		h          Hunk
		start, end int
		want       bool
	}{
		{hunks[0], 1, 1, false}, {hunks[0], 2, 2, true}, {hunks[0], 1, 3, true}, {hunks[0], 3, 9, false},
		{hunks[1], 10, 10, true}, {hunks[1], 11, 12, true}, {hunks[1], 12, 13, false}, {hunks[1], 5, 9, false},
	} {
		if got := c.h.OverlapsOld(c.start, c.end); got != c.want {
			t.Errorf("%+v overlaps %d-%d = %v, want %v", c.h, c.start, c.end, got, c.want)
		}
	}
}
