package gitutil

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// Merges into an integration branch in a bare repository: a fast-forward, a merge commit
// in a temporary worktree that goes again, a conflict that names its files and leaves
// nothing, and uncommitted work committed from a snapshot's tree.
func TestMergeIntoTip(t *testing.T) {
	ctx := context.Background()
	work := t.TempDir()
	gittest.Run(t, work, "init", "-q", "-b", "main")
	gittest.Run(t, work, "config", "user.name", "Test")
	gittest.Run(t, work, "config", "user.email", "test@example.invalid")
	commit := func(name, body, msg string) string {
		writeSnapFile(t, work, name, body)
		gittest.Run(t, work, "add", "-A")
		gittest.Run(t, work, "commit", "-q", "-m", msg)
		return gittest.Run(t, work, "rev-parse", "HEAD")
	}
	base := commit("README.md", "base\n", "base")
	a := commit("a.txt", "a\n", "a")
	gittest.Run(t, work, "checkout", "-q", "-b", "b", base)
	b := commit("b.txt", "b\n", "b")
	gittest.Run(t, work, "checkout", "-q", "-b", "c", base)
	c := commit("a.txt", "not a\n", "c")
	bare := t.TempDir()
	gittest.Run(t, bare, "clone", "-q", "--bare", work, bare)
	gittest.Run(t, bare, "fetch", "-q", work, "+refs/heads/*:refs/heads/*")

	res, err := MergeIntoTip(ctx, bare, base, a, "merge a")
	if err != nil || !res.FastForward || res.Commit != a {
		t.Fatalf("fast-forward: %+v %v", res, err)
	}
	res, err = MergeIntoTip(ctx, bare, a, b, "merge b")
	if err != nil || res.FastForward || res.Commit == "" {
		t.Fatalf("merge: %+v %v", res, err)
	}
	if parents := gittest.Run(t, bare, "rev-list", "--parents", "-n1", res.Commit); parents != res.Commit+" "+a+" "+b {
		t.Fatalf("merge parents %q", parents)
	}
	if err := SetBranch(ctx, bare, "syre/epic/e1", res.Commit, ""); err != nil || BranchTip(ctx, bare, "syre/epic/e1") != res.Commit {
		t.Fatalf("set branch: %v", err)
	}
	tip := res.Commit
	res, err = MergeIntoTip(ctx, bare, tip, c, "merge c")
	if !errors.Is(err, ErrMergeConflict) || !slices.Equal(res.Conflicts, []string{"a.txt"}) {
		t.Fatalf("conflict: %+v %v", res, err)
	}
	if out := gittest.Run(t, bare, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") > 1 {
		t.Fatalf("a worktree is left:\n%s", out)
	}
	if res, err := MergeIntoTip(ctx, bare, tip, a, "again"); err != nil || res.Commit != tip {
		t.Fatalf("a commit in already: %+v %v", res, err)
	}

	// A snapshot of uncommitted work, committed on the hub on top of its HEAD.
	gittest.Run(t, work, "checkout", "-q", "main")
	writeSnapFile(t, work, "wip.txt", "wip\n")
	snap, err := CreateCheckoutSnapshot(ctx, work, "refs/syre/capture/op/repo", SnapshotOptions{Kind: SnapshotCapture})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, bare, "fetch", "-q", work, "+refs/syre/*:refs/syre/*")
	got, err := CommitOfTree(ctx, bare, snap.Commit, snap.Head, "left uncommitted")
	if err != nil || gittest.Run(t, bare, "show", got+":wip.txt") != "wip" || gittest.Run(t, bare, "rev-parse", got+"^") != a {
		t.Fatalf("commit of a snapshot: %s %v", got, err)
	}
}
