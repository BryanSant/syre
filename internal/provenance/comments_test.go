package provenance

import (
	"fmt"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
)

func TestMapLines(t *testing.T) {
	// Line 2 replaced by two lines, three lines inserted after line 5, line 9 removed.
	hunks := []gitutil.Hunk{
		{OldStart: 2, OldLines: 1, NewStart: 2, NewLines: 2},
		{OldStart: 5, OldLines: 0, NewStart: 7, NewLines: 3},
		{OldStart: 9, OldLines: 1, NewStart: 12, NewLines: 0},
	}
	cases := []struct{ start, end, a, b int }{
		{1, 1, 1, 1},   // before every hunk
		{2, 2, 2, 3},   // the changed line: what replaced it
		{3, 4, 4, 5},   // after the first hunk: one line down
		{5, 5, 6, 6},   // the line the insertion follows stays
		{6, 8, 10, 12}, // after the insertion: four lines down
		{9, 9, 12, 12}, // removed: the line before the gap
		{10, 10, 13, 13},
		{2, 6, 2, 10},
	}
	for _, c := range cases {
		if a, b := mapLines(hunks, c.start, c.end); a != c.a || b != c.b {
			t.Errorf("lines %d-%d map to %d-%d, want %d-%d", c.start, c.end, a, b, c.a, c.b)
		}
	}
	// The file is gone: one hunk removing everything.
	gone := []gitutil.Hunk{{OldStart: 1, OldLines: 10, NewStart: 0, NewLines: 0}}
	if a, b := mapLines(gone, 3, 4); a != 0 || b != 0 {
		t.Fatalf("a gone file's lines map to %d-%d", a, b)
	}
}

func TestCommentsAt(t *testing.T) {
	cs := []ReviewComment{
		{ID: "file", Path: "a.go", Side: SideFile},
		{ID: "near", Path: "a.go", Side: SideNew, Start: 9, End: 10},
		{ID: "on", Path: "a.go", Side: SideNew, Start: 4, End: 6},
		{ID: "far", Path: "a.go", Side: SideNew, Start: 30, End: 30},
		{ID: "lost", Path: "a.go", Side: SideNew},
		{ID: "other", Path: "b.go", Side: SideNew, Start: 5, End: 5},
	}
	h := &Hunk{Path: "a.go", Start: 3, Count: 8}
	got := ""
	for _, c := range commentsAt(cs, "a.go", 5, h) {
		got += fmt.Sprintf("%s:%s ", c.ID, c.Anchor)
	}
	if want := "on:line near:hunk file:file "; got != want {
		t.Fatalf("comments %q, want %q", got, want)
	}
	// Line unknown (a fingerprint match): the hunk's.
	got = ""
	for _, c := range commentsAt(cs, "a.go", 0, h) {
		got += fmt.Sprintf("%s:%s ", c.ID, c.Anchor)
	}
	if want := "near:hunk on:hunk file:file "; got != want {
		t.Fatalf("comments without a line %q, want %q", got, want)
	}
}
