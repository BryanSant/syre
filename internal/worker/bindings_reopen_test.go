package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// An issue's chat reopened on a machine (a dormant chat resumed by Request changes, a
// syred restarted) asks for its own issue folder as the root: its worktree is the one it
// had, with its uncommitted work, not a new one nested inside the folder.
func TestProvisionBindingsReopenedInTheIssueFolder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	checkout := filepath.Join(root, "checkouts", "demo")
	initTestRepo(t, checkout, "main")
	bindings := []protocol.TaskRepoBinding{{RepoName: "demo", CheckoutPath: checkout, TargetBranch: "syre/ix"}}
	first, err := provisionBindings(ctx, []string{root}, root, "ix", "ix", bindings, true, repoCloner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := first.worktrees[0].WorktreePath
	if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := provisionBindings(ctx, []string{root}, gitutil.CheckoutWorkdir(root, "ix"), "ix", "ix", bindings, true, repoCloner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	same := func(a, b string) bool {
		return filepath.Clean(filepath.FromSlash(a)) == filepath.Clean(filepath.FromSlash(b))
	}
	if !same(again.workdir, first.workdir) || !same(again.worktrees[0].WorktreePath, wt) {
		t.Fatalf("reopened in %s (%s), want %s (%s)", again.workdir, again.worktrees[0].WorktreePath, first.workdir, wt)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "work.txt")); err != nil || string(b) != "uncommitted\n" {
		t.Fatalf("the uncommitted work: %q %v", b, err)
	}
}
