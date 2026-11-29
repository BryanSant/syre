package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// The ticket layout (SYR-RWCFE): the worktree goes to <root>/.syre/tickets/<ticket>/<repo>;
// a second apply reuses it, stashing what it had uncommitted; undo removes it, its
// branch and the empty ticket dir, and refuses what a migration doesn't set up.
func TestMigrateApplyTicketLayoutReusesAndUndoes(t *testing.T) {
	ctx := context.Background()
	f := newMigrateFixture(t)
	root, err := filepath.EvalSymlinks(filepath.Dir(f.checkoutB))
	if err != nil {
		t.Fatal(err)
	}
	f.checkoutB = filepath.Join(root, "demo")
	roots := []string{root}
	p := f.payload()
	p.TicketDir, p.RepoName = "tk-1", "demo"
	res := migrateApply(ctx, f.stateB, roots, p)
	want := filepath.Join(root, ".syre", "tickets", "tk-1", "demo")
	if !res.OK || res.WorktreePath != want || res.Reused || !res.CreatedBranch {
		t.Fatalf("apply: %+v (want %s)", res, want)
	}
	if got := readFileT(t, filepath.Join(want, "new.txt")); got != "untracked\n" {
		t.Fatalf("new.txt %q", got)
	}

	// An earlier run's leftovers there are stashed, not lost; the moved work wins.
	_ = os.WriteFile(filepath.Join(want, "junk.txt"), []byte("left behind\n"), 0o644)
	f.restage(t)
	p = f.payload()
	p.TicketDir, p.RepoName, p.WorktreeName = "tk-1", "demo", "t-abc-m3"
	res = migrateApply(ctx, f.stateB, roots, p)
	if !res.OK || !res.Reused || res.Stashed == "" || res.CreatedBranch {
		t.Fatalf("second apply: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(want, "junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("junk.txt still in the worktree: %v", err)
	}
	if got := readFileT(t, filepath.Join(want, "new.txt")); got != "untracked\n" {
		t.Fatalf("new.txt after the reuse %q", got)
	}
	if list := gitRun(t, f.checkoutB, "stash", "list"); !strings.Contains(list, "by an earlier run") {
		t.Fatalf("stash list %q", list)
	}

	// Undo refuses what a migration doesn't set up.
	if u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, WorktreePath: filepath.Join(root, "elsewhere")}); u.OK {
		t.Fatal("undo removed a worktree outside the migration layouts")
	}
	if u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, RemoveCheckout: true}); u.OK || !strings.Contains(u.Error, "left alone") {
		t.Fatalf("undo of a checkout the migration didn't create: %+v", u)
	}
	u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, WorktreePath: want, Branch: "feature/x", DeleteBranch: true})
	if !u.OK {
		t.Fatalf("undo: %s", u.Error)
	}
	if _, err := os.Stat(filepath.Dir(want)); !os.IsNotExist(err) {
		t.Fatalf("ticket dir still there: %v", err)
	}
	if out := gitRun(t, f.checkoutB, "branch", "--list", "feature/x"); out != "" {
		t.Fatalf("branch still there: %q", out)
	}
}

// A checkout migrate.checkout created is marked, so undo may remove it.
func TestMigrateUndoRemovesACreatedCheckout(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	co := migrateCheckout(ctx, []string{root}, []string{root}, protocol.MigrateCheckoutPayload{RepoName: "fresh"})
	if !co.OK || !co.Created {
		t.Fatalf("checkout %+v", co)
	}
	if u := migrateUndo(ctx, []string{root}, protocol.MigrateUndoPayload{Checkout: co.Path, RemoveCheckout: true}); !u.OK {
		t.Fatalf("undo: %s", u.Error)
	}
	if _, err := os.Stat(co.Path); !os.IsNotExist(err) {
		t.Fatalf("created checkout still there: %v", err)
	}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
