package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// The issue layout (SYR-RWCFE): the checkout goes to <root>/.syre/checkouts/<issue>/<repo>;
// a second apply reuses it, stashing what it had uncommitted; undo removes it and the
// empty issue dir, and refuses what a migration doesn't set up.
func TestMigrateApplyIssueLayoutReusesAndUndoes(t *testing.T) {
	ctx := context.Background()
	f := newMigrateFixture(t)
	roots := f.roots()
	p := f.payload()
	p.Dir = "i1"
	res := migrateApply(ctx, f.stateB, roots, p)
	want := gitutil.CheckoutPath(f.root, "i1", "demo")
	if !res.OK || res.WorktreePath != want || res.Reused {
		t.Fatalf("apply: %+v (want %s)", res, want)
	}
	if got := readFileT(t, filepath.Join(want, "new.txt")); got != "untracked\n" {
		t.Fatalf("new.txt %q", got)
	}

	// An earlier run's leftovers there are stashed, not lost; the moved work wins.
	_ = os.WriteFile(filepath.Join(want, "junk.txt"), []byte("left behind\n"), 0o644)
	f.restage(t)
	p = f.payload()
	p.Dir, p.MoveID = "i1", "m3"
	res = migrateApply(ctx, f.stateB, roots, p)
	if !res.OK || !res.Reused || res.Stashed == "" {
		t.Fatalf("second apply: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(want, "junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("junk.txt still in the checkout: %v", err)
	}
	if got := readFileT(t, filepath.Join(want, "new.txt")); got != "untracked\n" {
		t.Fatalf("new.txt after the reuse %q", got)
	}
	if list := gitRun(t, want, "stash", "list"); !strings.Contains(list, "by an earlier run") {
		t.Fatalf("stash list %q", list)
	}

	// A reused checkout whose branch has commits the moved work doesn't is left alone.
	gitRun(t, want, "stash", "-q", "--include-untracked")
	gitRun(t, want, "commit", "-q", "--allow-empty", "-m", "later")
	later := gitRun(t, want, "rev-parse", "HEAD")
	f.restage(t)
	if res := migrateApply(ctx, f.stateB, roots, p); res.OK || !strings.Contains(res.Error, "left alone") {
		t.Fatalf("apply over a later branch: %+v", res)
	}
	if gitRun(t, want, "rev-parse", "HEAD") != later {
		t.Fatal("the reused checkout's branch moved")
	}

	// Undo refuses what a migration doesn't set up.
	for _, wt := range []string{filepath.Join(f.root, "elsewhere"), f.checkoutB, gitutil.CheckoutPath(t.TempDir(), "i1", "demo")} {
		if u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, WorktreePath: wt}); u.OK {
			t.Fatalf("undo removed %s", wt)
		}
	}
	if u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, RemoveCheckout: true}); u.OK || !strings.Contains(u.Error, "left alone") {
		t.Fatalf("undo of a checkout the migration didn't create: %+v", u)
	}
	if u := migrateUndo(ctx, roots, protocol.MigrateUndoPayload{Checkout: f.checkoutB, WorktreePath: want}); !u.OK {
		t.Fatalf("undo: %s", u.Error)
	}
	if _, err := os.Stat(filepath.Dir(want)); !os.IsNotExist(err) {
		t.Fatalf("issue dir still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.checkoutB, ".git")); err != nil {
		t.Fatalf("B's checkout: %v", err)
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
