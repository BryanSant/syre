package gitutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestValidatePathSegment(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "../x", "../../etc", "a/b", `a\b`, "/abs", "c:x"} {
		if err := ValidatePathSegment(bad); !errors.Is(err, ErrInvalidPathSegment) {
			t.Fatalf("ValidatePathSegment(%q) = %v; want ErrInvalidPathSegment", bad, err)
		}
	}
	if err := ValidatePathSegment("11111111-2222-3333-4444-555555555555"); err != nil {
		t.Fatal(err)
	}
}

func TestSplitCheckoutPath(t *testing.T) {
	root := t.TempDir()
	l, ok := SplitCheckoutPath(CheckoutPath(root, "SYR-7QK3M", "api"))
	if !ok || l.Root != root || l.Kind != CheckoutsDir || l.SID != "SYR-7QK3M" || l.Repo != "api" {
		t.Fatalf("SplitCheckoutPath = %+v, %v", l, ok)
	}
	if l, ok := SplitCheckoutPath(filepath.Join(PipelineWorkdir(root, "pl1"), "app")); !ok || l.Kind != PipelinesDir {
		t.Fatalf("a pipeline run's checkout = %+v, %v", l, ok)
	}
	for _, p := range []string{
		root,
		CheckoutWorkdir(root, "s1"), // the sid directory
		filepath.Join(CheckoutPath(root, "s1", "api"), "src"), // inside a checkout
		CloneDir(root, "api"),
		filepath.Join(root, "src", "checkouts", "s1", "api"), // not under .syre
		filepath.Join(root, ".syre", "issues", "s1", "api"),  // the old layout
	} {
		if l, ok := SplitCheckoutPath(p); ok {
			t.Fatalf("SplitCheckoutPath(%s) = %+v, want not a checkout", p, l)
		}
	}
}

// sourceWithOrigin is a user's checkout with a bare origin, a credential helper and a
// branch the user has checked out.
func sourceWithOrigin(t *testing.T) (repo, bare string) {
	t.Helper()
	ctx := context.Background()
	repo, bare = initTestRepo(t, true)
	mustRun := func(dir string, args ...string) {
		t.Helper()
		if _, err := runGit(ctx, dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(repo, "remote", "set-head", "origin", "main")
	mustRun(repo, "config", "--local", "--add", "credential.helper", "")
	mustRun(repo, "config", "--local", "--add", "credential.helper", "!syred git-credential")
	mustRun(repo, "config", "--local", "remote.origin.pushurl", bare)
	return repo, bare
}

func TestCreateCheckoutIsAClone(t *testing.T) {
	ctx := context.Background()
	repo, bare := sourceWithOrigin(t)
	root := filepath.Join(filepath.Dir(repo), "work")
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: CheckoutPath(root, "i1", "repo"), BaseBranch: "main", Branch: "syre/i1"})
	if err != nil {
		t.Fatal(err)
	}
	head, _ := CurrentSHA(ctx, repo)
	if co.BaseSHA != head || co.Branch != "syre/i1" || co.Source != repo {
		t.Fatalf("checkout = %+v, want base %s", co, head)
	}
	// Its own repository (a .git directory, no checkout of the source's).
	if fi, err := os.Lstat(filepath.Join(co.Path, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf(".git of the checkout: %v", err)
	}
	if out, _ := runGit(ctx, repo, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Fatalf("the source has checkouts:\n%s", out)
	}
	if !IsManagedCheckout(ctx, co.Path) || !IsManagedCheckout(ctx, filepath.Join(co.Path)) || IsManagedCheckout(ctx, repo) {
		t.Fatal("IsManagedCheckout")
	}
	if got := CheckoutSource(ctx, co.Path); !pathutil.SameDir(got, repo) {
		t.Fatalf("CheckoutSource = %q, want %q", got, repo)
	}
	// The source's remote, its tracking branches and default branch, push URL and
	// credential helpers; syre-local back to the source.
	want := map[string]string{
		"remote.origin.url":     bare,
		"remote.origin.pushurl": bare,
		"remote.syre-local.url": repo,
	}
	for key, v := range want {
		if got, err := runGit(ctx, co.Path, "config", "--get", key); err != nil || !pathutil.SameDir(got, v) {
			t.Fatalf("%s = %q (%v), want %q", key, got, err, v)
		}
	}
	if got := configValues(ctx, co.Path, "credential.helper"); len(got) != 2 || got[0] != "" || got[1] != "!syred git-credential" {
		t.Fatalf("credential.helper = %q", got)
	}
	if got, _ := runGit(ctx, co.Path, "rev-parse", "refs/remotes/origin/main"); got != head {
		t.Fatalf("origin/main = %q, want %s", got, head)
	}
	if info := RepoGitInfo(ctx, co.Path); info.RemoteName != "origin" || info.DefaultBranch != "main" || info.Branch != "syre/i1" || info.Dirty {
		t.Fatalf("RepoGitInfo = %+v", info)
	}
	// The work tree is checked out.
	if b, err := os.ReadFile(filepath.Join(co.Path, "README.md")); err != nil || string(b) != "hello\n" {
		t.Fatalf("README.md = %q, %v", b, err)
	}
	// A path that is there already is refused.
	if _, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: co.Path, Branch: "syre/i1"}); err == nil {
		t.Fatal("a second checkout at the same path")
	}
}

func TestCreateCheckoutLocalOnlySource(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: CheckoutPath(t.TempDir(), "t1", "repo"), Branch: "syre/t1"})
	if err != nil {
		t.Fatal(err)
	}
	// syre-local is never the primary remote: there is none to push to.
	if info := RepoGitInfo(ctx, co.Path); info.HasRemote || info.RemoteName != "" || info.DefaultBranch != "main" {
		t.Fatalf("RepoGitInfo = %+v", info)
	}
	if res := PushBranch(ctx, co.Path, protocol.GitPushRequest{}); res.OK || !strings.Contains(res.Error, "no git remote") {
		t.Fatalf("PushBranch = %+v", res)
	}
}

func TestCreateCheckoutEmptySource(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	if _, err := runGit(ctx, repo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: CheckoutPath(t.TempDir(), "t1", "repo"), Branch: "syre/t1"})
	if err != nil {
		t.Fatal(err)
	}
	if co.BaseSHA != "" {
		t.Fatalf("BaseSHA = %q", co.BaseSHA)
	}
	if b, _ := runGit(ctx, co.Path, "symbolic-ref", "--short", "HEAD"); b != "syre/t1" {
		t.Fatalf("HEAD = %q", b)
	}
}

// The user can have the task's branch checked out in their own checkout while Syre's
// checkout works on it: a clone locks no branch.
func TestCheckoutLocksNoBranch(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	if _, err := runGit(ctx, repo, "checkout", "-q", "-b", "feat/shared"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "user.txt"), "the user's\n")
	if _, err := runGit(ctx, repo, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-q", "-m", "user work"); err != nil {
		t.Fatal(err)
	}
	userHead, _ := CurrentSHA(ctx, repo)
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: CheckoutPath(t.TempDir(), "i2", "repo"), BaseBranch: "main", Branch: "feat/shared"})
	if err != nil {
		t.Fatalf("the branch checked out in the user's checkout: %v", err)
	}
	// The checkout continues the source's branch.
	if co.BaseSHA != userHead {
		t.Fatalf("BaseSHA = %s, want the branch's head %s", co.BaseSHA, userHead)
	}
	if b, _ := runGit(ctx, co.Path, "symbolic-ref", "--short", "HEAD"); b != "feat/shared" {
		t.Fatalf("checkout on %q", b)
	}
	// And the user can still switch branches in theirs.
	if _, err := runGit(ctx, repo, "checkout", "-q", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "-q", "feat/shared"); err != nil {
		t.Fatal(err)
	}
}

// Delivery from a checkout reaches the user's repository through syre-local: a
// local-only merge lands on the source's main (fast-forwarding a clean checkout of it),
// and the push mode updates the source's copy of the remote's branch.
func TestCheckoutDeliversThroughSyreLocal(t *testing.T) {
	ctx := context.Background()
	t.Run("local", func(t *testing.T) {
		repo, _ := initTestRepo(t, false)
		wt, _, err := createCheckout(ctx, repo, "s1", "syre/s1")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, "feature.txt"), "feature\n")
		res := MergeBranch(ctx, wt, protocol.GitMergeRequest{Style: "squash", CommitMessage: "Feature", TaskSID: "s1"})
		if !res.OK || !res.Merged || res.Pushed {
			t.Fatalf("MergeBranch = %+v", res)
		}
		if head, _ := CurrentSHA(ctx, repo); head != res.MergeSHA {
			t.Fatalf("source main = %s, want %s", head, res.MergeSHA)
		}
		if b, err := os.ReadFile(filepath.Join(repo, "feature.txt")); err != nil || string(b) != "feature\n" {
			t.Fatalf("feature.txt in the source = %q, %v", b, err)
		}
		// No transfer ref is left in the user's repository.
		if out, _ := runGit(ctx, repo, "for-each-ref", "refs/syre/"); out != "" {
			t.Fatalf("refs left in the source:\n%s", out)
		}
		assertNoTempWorktrees(t, repo, wt)
	})
	t.Run("remote", func(t *testing.T) {
		repo, bare := initTestRepo(t, true)
		if _, err := runGit(ctx, repo, "checkout", "-q", "-b", "user/wip"); err != nil {
			t.Fatal(err)
		}
		wt, _, err := createCheckout(ctx, repo, "s2", "syre/s2")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, "feature.txt"), "feature\n")
		res := MergeBranch(ctx, wt, protocol.GitMergeRequest{Style: "merge", Push: true, CommitMessage: "Feature", TaskSID: "s2"})
		if !res.OK || !res.Pushed || res.LocalBehind {
			t.Fatalf("MergeBranch = %+v", res)
		}
		for _, c := range []struct{ dir, ref string }{{bare, "refs/heads/main"}, {repo, "refs/heads/main"}, {repo, "refs/remotes/origin/main"}} {
			if got, _ := runGit(ctx, c.dir, "rev-parse", c.ref); got != res.MergeSHA {
				t.Fatalf("%s in %s = %s, want %s", c.ref, c.dir, got, res.MergeSHA)
			}
		}
	})
}

// The checkout's snapshots and decision checkpoints are its own refs: the source never
// sees them, and they go with the checkout.
func TestRemoveCheckoutReapsItsRefs(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	wt, _, err := createCheckout(ctx, repo, "s3", "syre/s3")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "wip.txt"), "wip\n")
	if _, _, err := CreateDecisionCheckpoint(ctx, wt, "q1"); err != nil {
		t.Fatal(err)
	}
	ref, err := TurnRef("c1", 1, "repo", SnapshotTurnAfter)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateCheckoutSnapshot(ctx, wt, ref, SnapshotOptions{Kind: SnapshotTurnAfter}); err != nil {
		t.Fatal(err)
	}
	if out, _ := runGit(ctx, wt, "for-each-ref", "--format=%(refname)", "refs/syre/"); strings.Count(out, "refs/syre/") != 2 {
		t.Fatalf("checkout refs:\n%s", out)
	}
	if out, _ := runGit(ctx, repo, "for-each-ref", "refs/syre/"); out != "" {
		t.Fatalf("the source has the checkout's refs:\n%s", out)
	}
	if err := ReapSyreRefs(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if out, _ := runGit(ctx, wt, "for-each-ref", "refs/syre/"); out != "" {
		t.Fatalf("refs left after the reap:\n%s", out)
	}
	if err := RemoveCheckout(ctx, wt, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(wt)); !os.IsNotExist(err) {
		t.Fatalf("the sid directory is left: %v", err)
	}
	// Without keepBranch the branch is not pushed to the source.
	if _, err := runGit(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/syre/s3"); err == nil {
		t.Fatal("the branch went to the source")
	}
	// Removing it again is fine.
	if err := RemoveCheckout(ctx, wt, true); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveCheckoutKeepsTheBranchOrTheCheckout(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	wt, _, err := createCheckout(ctx, repo, "s4", "syre/s4")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "a.txt"), "a\n")
	if _, err := runGit(ctx, wt, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wt, "commit", "-q", "-m", "a"); err != nil {
		t.Fatal(err)
	}
	head, _ := CurrentSHA(ctx, wt)
	// The source has the branch with commits of its own: the checkout stays.
	if _, err := runGit(ctx, repo, "branch", "syre/s4", "main"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "b.txt"), "b\n")
	if _, err := runGit(ctx, repo, "checkout", "-q", "syre/s4"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-q", "-m", "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "-q", "main"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCheckout(ctx, wt, true); err == nil {
		t.Fatal("a branch the source cannot take was dropped")
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("the checkout went: %v", err)
	}
	// Once the source can take it, the branch moves there and the checkout goes.
	if _, err := runGit(ctx, repo, "branch", "-D", "syre/s4"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveCheckout(ctx, wt, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := runGit(ctx, repo, "rev-parse", "refs/heads/syre/s4"); got != head {
		t.Fatalf("source syre/s4 = %q, want %s", got, head)
	}
}

func TestRemoveCheckoutRefusesPathsOutsideTheLayout(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	for _, p := range []string{repo, filepath.Join(repo, ".syre", "issues", "i1", "repo"), filepath.Dir(repo)} {
		if err := RemoveCheckout(ctx, p, false); !errors.Is(err, ErrNotManagedCheckout) {
			t.Fatalf("RemoveCheckout(%s) = %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatal(err)
	}
}

func TestCreateCheckoutStackConflictLeavesNothing(t *testing.T) {
	ctx := context.Background()
	repo, _ := initTestRepo(t, false)
	for _, b := range []string{"syre/c1", "syre/c2"} {
		if _, err := runGit(ctx, repo, "checkout", "-q", "-b", b, "main"); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "README.md"), "from "+b+"\n")
		if _, err := runGit(ctx, repo, "commit", "-q", "-am", b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runGit(ctx, repo, "checkout", "-q", "main"); err != nil {
		t.Fatal(err)
	}
	path := CheckoutPath(t.TempDir(), "dep", "repo")
	_, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: path, BaseBranch: "main", Branch: "syre/dep", StackOn: []string{"syre/c1", "syre/c2"}})
	var conflict *StackConflictError
	if !errors.As(err, &conflict) || conflict.Branch != "syre/c2" || len(conflict.Files) != 1 || conflict.Files[0] != "README.md" {
		t.Fatalf("CreateCheckout = %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the checkout is left: %v", err)
	}
	// Two blockers that merge cleanly are both in.
	if _, err := runGit(ctx, repo, "checkout", "-q", "-b", "syre/c3", "main"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "c3.txt"), "c3\n")
	if _, err := runGit(ctx, repo, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-q", "-m", "c3"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "checkout", "-q", "main"); err != nil {
		t.Fatal(err)
	}
	co, err := CreateCheckout(ctx, CheckoutSpec{Source: repo, Path: path, BaseBranch: "main", Branch: "syre/dep", StackOn: []string{"syre/c1", "syre/c3"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"c3.txt", "README.md"} {
		if _, err := os.Stat(filepath.Join(co.Path, f)); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(co.Path, "README.md")); string(b) != "from syre/c1\n" {
		t.Fatalf("README.md = %q", b)
	}
}
