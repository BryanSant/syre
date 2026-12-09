package githost_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// A hosted repo's shadow repo borrows its objects: a commit pushed to the repo is in the
// shadow at once. Another repo's shadow is a plain bare repo. Neither is a hosted repo,
// and a repo id that is no path segment is refused.
func TestShadowRepos(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	work := filepath.Join(t.TempDir(), "work")
	if out, err := gittest.Try(t, filepath.Dir(work), "clone", "-q", w.url(t, personToken), work); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "a"}, {"push", "-q", "origin", "main"}} {
		if out, err := gittest.Try(t, work, args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	head, _ := gittest.Try(t, work, "rev-parse", "HEAD")

	shadow, err := w.svc.Shadow(ctx, "repo-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := w.svc.Shadow(ctx, "repo-1"); err != nil || again != shadow {
		t.Fatalf("second Shadow %s %v", again, err)
	}
	if out, err := gittest.Try(t, shadow, "cat-file", "-e", head+"^{commit}"); err != nil {
		t.Fatalf("the hosted repo's shadow lacks its commit: %v %s", err, out)
	}
	if refs, _ := gittest.Try(t, shadow, "for-each-ref"); refs != "" {
		t.Fatalf("a new shadow has refs: %s", refs)
	}
	other, err := w.svc.Shadow(ctx, "repo-2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gittest.Try(t, other, "cat-file", "-e", head+"^{commit}"); err == nil {
		t.Fatal("another repo's shadow has the hosted repo's objects")
	}
	if list, _ := w.svc.List(ctx); len(list) != 1 {
		t.Fatalf("shadows listed as hosted repos: %+v", list)
	}
	if err := w.svc.GCShadow(ctx, "repo-2"); err != nil {
		t.Fatal(err)
	}
	if err := w.svc.DeleteShadow(ctx, "repo-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("deleted shadow: %v", err)
	}
	if _, err := w.svc.Shadow(ctx, "../x"); !errors.Is(err, githost.ErrInvalid) {
		t.Fatalf("a path as a repo id: %v", err)
	}
}
