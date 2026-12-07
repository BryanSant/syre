package gitutil

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The provenance domain's reads: blame (with renames followed), parents, trailers, patch
// ids that survive a rebase, a zero-context patch, commits of a tree, and refs dropped by
// prefix.
func TestProvenanceGit(t *testing.T) {
	t.Parallel()
	dir := initCheckpointTestRepo(t)
	ctx := context.Background()
	commit := func(msg string) string {
		mustRunGit(t, dir, "add", "-A")
		mustRunGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "-m", msg)
		return mustRunGit(t, dir, "rev-parse", "HEAD")
	}
	writeSnapFile(t, dir, "a.txt", "one\ntwo\n")
	c1 := commit("one")
	writeSnapFile(t, dir, "a.txt", "one\ntwo\nthree\n")
	c2 := commit("three\n\nSyre-Issue: I1\nSyre-Chat: C1")
	mustRunGit(t, dir, "mv", "a.txt", "b.txt")
	c3 := commit("rename")

	lines, err := Blame(ctx, dir, c3, "b.txt", nil)
	if err != nil || len(lines) != 3 {
		t.Fatalf("blame %+v %v", lines, err)
	}
	if l := lines[2]; l.Commit != c2 || l.OrigLine != 3 || l.OrigPath != "a.txt" || l.Line != 3 || l.Text != "three" {
		t.Fatalf("line 3 %+v", l)
	}
	if one, err := Blame(ctx, dir, c3, "b.txt", [][2]int{{1, 1}}); err != nil || len(one) != 1 || one[0].Commit != c1 {
		t.Fatalf("line 1 %+v %v", one, err)
	}

	if p, err := CommitParents(ctx, dir, c3); err != nil || !slices.Equal(p, []string{c2}) {
		t.Fatalf("parents %v %v", p, err)
	}
	if !IsAncestor(ctx, dir, c1, c3) || IsAncestor(ctx, dir, c3, c1) {
		t.Fatal("ancestry")
	}
	if tr, err := CommitTrailers(ctx, dir, c2); err != nil || !slices.Equal(tr, []Trailer{{"Syre-Issue", "I1"}, {"Syre-Chat", "C1"}}) {
		t.Fatalf("trailers %+v %v", tr, err)
	}

	// The same change on another parent has the same patch id.
	mustRunGit(t, dir, "checkout", "-q", "-b", "other", c1)
	writeSnapFile(t, dir, "z.txt", "z\n")
	commit("z")
	mustRunGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "cherry-pick", c2)
	picked := mustRunGit(t, dir, "rev-parse", "HEAD")
	ids, err := PatchIDs(ctx, dir, false, c1+".."+c3)
	if err != nil || len(ids) != 2 {
		t.Fatalf("patch ids %v %v", ids, err)
	}
	one, err := PatchIDs(ctx, dir, true, picked)
	if err != nil || one[picked] == "" || one[picked] != ids[c2] {
		t.Fatalf("the cherry-pick's patch id %v, the original's %s (%v)", one, ids[c2], err)
	}
	if _, err := PatchIDs(ctx, dir, false, "HEAD"); err == nil {
		t.Fatal("a symbolic revision was accepted")
	}

	patch, cut, err := ZeroContextPatch(ctx, dir, c1, c2, 0)
	if err != nil || cut || !strings.Contains(patch, "@@ -2,0 +3 @@ two\n+three\n") {
		t.Fatalf("zero-context patch %q %v", patch, err)
	}

	tree, err := CommitOfTree(ctx, dir, c3, c1, "chained")
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRunGit(t, dir, "rev-parse", tree+"^{tree}"); got != mustRunGit(t, dir, "rev-parse", c3+"^{tree}") {
		t.Fatal("the chained commit's tree differs")
	}

	if err := SetSnapshotRefs(ctx, dir, map[string]string{"refs/syre/fetch/p1/" + c1: c1, "refs/syre/fetch/p1/" + c2: c2, "refs/syre/keep/x": c3}); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRefsUnder(ctx, dir, "refs/syre/fetch/p1/"); err != nil {
		t.Fatal(err)
	}
	if left := mustRunGit(t, dir, "for-each-ref", "--format=%(refname)", "refs/syre/"); left != "refs/syre/keep/x" {
		t.Fatalf("refs left %q", left)
	}
	if err := DeleteRefsUnder(ctx, dir, "refs/heads/"); err == nil {
		t.Fatal("refs outside refs/syre/ were deleted")
	}
}
