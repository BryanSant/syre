package gitutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidRefAndSHA(t *testing.T) {
	for _, ok := range []string{"main", "release/1.2", "v1.0.0", "feat/x-y_z"} {
		if !ValidRef(ok) {
			t.Errorf("ValidRef(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "-x", "a..b", "a b", "a~1", "HEAD^", "x:y", "a@{1}", "x.lock", "--upload-pack=evil"} {
		if ValidRef(bad) {
			t.Errorf("ValidRef(%q) = true", bad)
		}
	}
	if !ValidSHA("1a2b3c4d") || ValidSHA("main") || ValidSHA("-1a2b") || ValidSHA("abc") {
		t.Fatal("ValidSHA")
	}
}

// A run's commit is found locally, fetched from the remote when the checkout does not
// have it yet, or resolved from a branch name; the checkout is detached at it.
func TestResolveCommitAndDetachedCheckout(t *testing.T) {
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(dir, file, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(msg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", file)
		git(dir, "commit", "-q", "-m", msg)
		return git(dir, "rev-parse", "HEAD")
	}

	origin := filepath.Join(t.TempDir(), "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	git(origin, "init", "-q", "-b", "main")
	git(origin, "config", "user.email", "t@example.com")
	git(origin, "config", "user.name", "T")
	first := commit(origin, "a.txt", "first")

	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", origin, clone).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}

	// Local: the clone has it.
	if got, err := ResolveCommit(ctx, clone, "", first[:10]); err != nil || got != first {
		t.Fatalf("local commit: %q %v", got, err)
	}
	// Merged after the clone: fetched by id.
	second := commit(origin, "b.txt", "second")
	if got, err := ResolveCommit(ctx, clone, "main", second); err != nil || got != second {
		t.Fatalf("fetched commit: %q %v", got, err)
	}
	// A ref resolves to the remote's head, not the stale local branch.
	third := commit(origin, "c.txt", "third")
	if got, err := ResolveCommit(ctx, clone, "main", ""); err != nil || got != third {
		t.Fatalf("ref head: %q %v (local main is %s)", got, err, git(clone, "rev-parse", "main"))
	}
	if _, err := ResolveCommit(ctx, clone, "", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"); err == nil {
		t.Fatal("a commit the remote does not have resolved")
	}
	if _, err := ResolveCommit(ctx, clone, "--upload-pack=x", ""); err == nil {
		t.Fatal("an option resolved as a ref")
	}
	if _, err := ResolveCommit(ctx, clone, "nope", ""); err == nil {
		t.Fatal("an unknown branch resolved")
	}

	wt := PipelineWorkdir(t.TempDir(), "pl7qk3m")
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: clone, Path: filepath.Join(wt, "app"), Commit: second})
	if err != nil {
		t.Fatal(err)
	}
	if head := git(co.Path, "rev-parse", "HEAD"); head != second {
		t.Fatalf("checkout HEAD %s, want %s", head, second)
	}
	if branch, _ := exec.Command("git", "-C", co.Path, "symbolic-ref", "-q", "HEAD").Output(); len(branch) != 0 {
		t.Fatalf("checkout is on a branch: %s", branch)
	}
	if _, err := os.Stat(filepath.Join(co.Path, "c.txt")); !os.IsNotExist(err) {
		t.Fatal("checkout has a later commit's file")
	}
	if _, err := CreateCheckout(ctx, CheckoutSpec{Source: clone, Path: co.Path, Commit: second}); err == nil {
		t.Fatal("a second checkout at the same path")
	}
	if err := RemoveCheckout(ctx, co.Path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("the run's directory is still there: %v", err)
	}
	if out := git(clone, "worktree", "list"); strings.Contains(out, "pl7qk3m") {
		t.Fatalf("the source lists a checkout of the run:\n%s", out)
	}
}
