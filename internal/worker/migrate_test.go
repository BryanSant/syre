package worker

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/payload"
	"github.com/BryanSant/syre/internal/transfer/stage"
)

func TestParseGitListings(t *testing.T) {
	got := parsePorcelainZ(" M a.go\x00?? new dir/x.txt\x00R  b.go\x00old.go\x00 D gone\x00")
	want := []protocol.MigrateFile{{Path: "a.go", Status: "M"}, {Path: "new dir/x.txt", Status: "??"}, {Path: "b.go", Status: "R"}, {Path: "gone", Status: "D"}}
	if !slices.Equal(got, want) {
		t.Fatalf("porcelain %+v", got)
	}
	got = parseNameStatusZ("A\x00a.go\x00R100\x00old.go\x00new.go\x00M\x00m.go\x00")
	want = []protocol.MigrateFile{{Path: "a.go", Status: "A"}, {Path: "new.go", Status: "R"}, {Path: "m.go", Status: "M"}}
	if !slices.Equal(got, want) {
		t.Fatalf("name-status %+v", got)
	}
}

// migrateFixture is a repo on "A" with a branch, a commit and WIP, its bundle and
// tarball staged on "B" as the transfer channel leaves them, and B's checkout.
type migrateFixture struct {
	srcBundle, srcTar string
	stateB, checkoutB string
	bundle, tarball   string
	head              string
	// root is B's work root (it holds checkoutB): migrateApply's allowed root.
	root string
}

// roots are the allowed roots a migration on B runs with.
func (f migrateFixture) roots() []string { return []string{f.root} }

func stageFile(t *testing.T, stateDir, src, name string) string {
	t.Helper()
	dir := stage.Dir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, name)
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

func newMigrateFixture(t *testing.T) migrateFixture {
	t.Helper()
	ctx := context.Background()
	a := filepath.Join(t.TempDir(), "demo")
	initTestRepo(t, a, "main")
	gitRun(t, a, "checkout", "-q", "-b", "feature/x")
	_ = os.WriteFile(filepath.Join(a, "f.txt"), []byte("committed\n"), 0o644)
	_ = os.WriteFile(filepath.Join(a, "gone.txt"), []byte("bye\n"), 0o644)
	gitRun(t, a, "add", ".")
	gitRun(t, a, "commit", "-q", "-m", "work")
	_ = os.WriteFile(filepath.Join(a, "f.txt"), []byte("committed\nwip\n"), 0o644)
	_ = os.Chmod(filepath.Join(a, "f.txt"), 0o755)
	_ = os.WriteFile(filepath.Join(a, "new.txt"), []byte("untracked\n"), 0o644)
	_ = os.Remove(filepath.Join(a, "gone.txt"))

	out := t.TempDir()
	bp, err := payload.Bundle(ctx, a, []string{"refs/heads/feature/x"}, filepath.Join(out, "b"))
	if err != nil {
		t.Fatal(err)
	}
	tp, err := payload.Tarball(ctx, a, filepath.Join(out, "t"))
	if err != nil {
		t.Fatal(err)
	}
	f := migrateFixture{srcBundle: bp.File, srcTar: tp.File, stateB: t.TempDir(), head: gitRun(t, a, "rev-parse", "HEAD")}
	f.restage(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.root, f.checkoutB = root, filepath.Join(root, "demo")
	if err := os.MkdirAll(f.checkoutB, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, f.checkoutB, "init", "-q")
	// CI runners have no global git identity: tests that commit in B need this one.
	gitRun(t, f.checkoutB, "config", "user.email", "test@example.com")
	gitRun(t, f.checkoutB, "config", "user.name", "Test")
	return f
}

// restage stages the bundle and the tarball on B again (an apply consumes them).
func (f *migrateFixture) restage(t *testing.T) {
	t.Helper()
	f.bundle = stageFile(t, f.stateB, f.srcBundle, "bundle-01a22495-5181-74ab-afcb-1f65c28a9431")
	f.tarball = stageFile(t, f.stateB, f.srcTar, "worktree-01a22495-5181-74ab-afcb-1f65c28a9432")
}

func (f migrateFixture) payload() protocol.MigrateApplyPayload {
	return protocol.MigrateApplyPayload{MoveID: "m", Checkout: f.checkoutB, Branch: "feature/x", Commit: f.head,
		BundlePath: f.bundle, BundleRef: "refs/heads/feature/x", TarballPath: f.tarball, Dir: "t-abc-m2", RepoName: "demo"}
}

func TestMigrateApplyRestoresTheWork(t *testing.T) {
	f := newMigrateFixture(t)
	res := migrateApply(context.Background(), f.stateB, f.roots(), f.payload())
	if !res.OK {
		t.Fatalf("apply: %s", res.Error)
	}
	wt := res.WorktreePath
	if wt != gitutil.CheckoutPath(f.root, "t-abc-m2", "demo") || gitRun(t, wt, "rev-parse", "HEAD") != f.head || gitRun(t, wt, "symbolic-ref", "--short", "HEAD") != "feature/x" {
		t.Fatalf("checkout %+v", res)
	}
	// A checkout of B's checkout: no branch of B's is made or moved.
	if !gitutil.IsManagedCheckout(context.Background(), wt) || gitRun(t, f.checkoutB, "branch", "--list", "feature/x") != "" {
		t.Fatalf("checkout of %s: %+v", f.checkoutB, res)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "f.txt")); string(b) != "committed\nwip\n" {
		t.Fatalf("f.txt %q", b)
	}
	// Windows file systems have no exec bit to keep (os.Stat reports 0666 there).
	if fi, _ := os.Stat(filepath.Join(wt, "f.txt")); runtime.GOOS != "windows" && fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("f.txt lost its mode: %v", fi.Mode())
	}
	if _, err := os.Stat(filepath.Join(wt, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("gone.txt: %v", err)
	}
	if res.Removed != 1 || len(res.Uncommitted) != 3 {
		t.Fatalf("result %+v", res)
	}
	// The staged data and the temporary ref are gone.
	for _, p := range []string{f.bundle, f.tarball} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still staged", p)
		}
	}
	if out := gitRun(t, f.checkoutB, "for-each-ref", "refs/syre/"); out != "" {
		t.Fatalf("refs left: %s", out)
	}
}

// On a machine whose git writes CRLF on checkout (core.autocrlf=true, the Git for
// Windows default), the files the move didn't change are not reported as modified,
// and keep the line endings that machine's checkout gives them.
func TestMigrateApplyKeepsTheReceiversLineEndings(t *testing.T) {
	f := newMigrateFixture(t)
	gitRun(t, f.checkoutB, "config", "core.autocrlf", "true")
	res := migrateApply(context.Background(), f.stateB, f.roots(), f.payload())
	if !res.OK {
		t.Fatalf("apply: %s", res.Error)
	}
	var paths []string
	for _, u := range res.Uncommitted {
		paths = append(paths, u.Path)
	}
	if !slices.Equal(paths, []string{"f.txt", "gone.txt", "new.txt"}) {
		t.Fatalf("uncommitted %+v", res.Uncommitted)
	}
	if b, _ := os.ReadFile(filepath.Join(res.WorktreePath, "file.txt")); string(b) != "v1\r\n" {
		t.Fatalf("file.txt %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(res.WorktreePath, "f.txt")); string(b) != "committed\nwip\n" {
		t.Fatalf("f.txt %q", b) // changed work keeps the sender's bytes
	}
}

// B's own branch of the same name, diverged or checked out in a worktree of the user's,
// is left alone: the moved work is on the checkout's own branch.
func TestMigrateApplyLeavesBsBranchAlone(t *testing.T) {
	f := newMigrateFixture(t)
	gitRun(t, f.checkoutB, "commit", "-q", "--allow-empty", "-m", "other")
	gitRun(t, f.checkoutB, "branch", "feature/x")
	before := gitRun(t, f.checkoutB, "rev-parse", "feature/x")
	user := filepath.Join(t.TempDir(), "mine")
	gitRun(t, f.checkoutB, "worktree", "add", "-q", user, "feature/x")
	res := migrateApply(context.Background(), f.stateB, f.roots(), f.payload())
	if !res.OK || gitRun(t, res.WorktreePath, "rev-parse", "HEAD") != f.head || gitRun(t, res.WorktreePath, "symbolic-ref", "--short", "HEAD") != "feature/x" {
		t.Fatalf("apply %+v", res)
	}
	if gitRun(t, f.checkoutB, "rev-parse", "feature/x") != before || gitRun(t, user, "rev-parse", "HEAD") != before {
		t.Fatal("B's branch moved")
	}
}
func TestMigrateApplyRefusesUnstagedPathsAndBadCommits(t *testing.T) {
	f := newMigrateFixture(t)
	p := f.payload()
	p.BundlePath = "/etc/passwd"
	if res := migrateApply(context.Background(), f.stateB, f.roots(), p); res.OK || !strings.Contains(res.Error, "not staged") {
		t.Fatalf("outside path: %+v", res)
	}
	p = f.payload()
	p.Commit = strings.Repeat("0", 40)
	if res := migrateApply(context.Background(), f.stateB, f.roots(), p); res.OK || !strings.Contains(res.Error, "the sender has") {
		t.Fatalf("wrong commit: %+v", res)
	}
}

func writeTar(t *testing.T, path string, entries []tar.Header, bodies map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, h := range entries {
		body := bodies[h.Name]
		h.Size = int64(len(body))
		if h.Typeflag == tar.TypeSymlink {
			h.Size = 0
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(body))
		}
	}
	_ = tw.Close()
	_ = f.Close()
}

// The restore refuses entries that would escape the worktree: into .git, through a
// symlink the checkout has, or outside it.
func TestRestoreTarballStaysInside(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		entries []tar.Header
		setup   func(dir, outside string)
		want    string
	}{
		{"into .git", []tar.Header{{Name: ".git/config", Typeflag: tar.TypeReg, Mode: 0o644}}, nil, "inside .git"},
		{"dot-dot", []tar.Header{{Name: "../x", Typeflag: tar.TypeReg, Mode: 0o644}}, nil, "entry"},
		{"through a symlink", []tar.Header{{Name: "link/x", Typeflag: tar.TypeReg, Mode: 0o644}},
			func(dir, outside string) { _ = os.Symlink(outside, filepath.Join(dir, "link")) }, "symlink"},
		{"a link out", []tar.Header{{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "../../etc"}}, nil, "leaves the tree"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			initTestRepo(t, dir, "main")
			outside := t.TempDir()
			if c.setup != nil {
				c.setup(dir, outside)
			}
			file := filepath.Join(t.TempDir(), "t.tar")
			writeTar(t, file, c.entries, map[string]string{})
			_, _, err := restoreTarball(ctx, dir, file)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
			if m, _ := filepath.Glob(filepath.Join(outside, "*")); len(m) != 0 {
				t.Fatalf("wrote outside: %v", m)
			}
		})
	}
}

func TestMigrateCheckoutClonesOrCreates(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "demo")
	initTestRepo(t, src, "main")
	root := t.TempDir()

	res := migrateCheckout(ctx, nil, []string{root}, protocol.MigrateCheckoutPayload{RepoName: "demo", RemoteURL: src})
	if want, _ := filepath.EvalSymlinks(root); !res.OK || !res.Cloned || res.Path != filepath.Join(want, "demo") {
		t.Fatalf("clone %+v", res)
	}
	// Again: the clone is there and is this repo.
	if again := migrateCheckout(ctx, nil, []string{root}, protocol.MigrateCheckoutPayload{RepoName: "demo", RemoteURL: src}); !again.OK || again.Cloned || again.Path != res.Path {
		t.Fatalf("reuse %+v", again)
	}
	// Another repo by the same name is refused.
	if other := migrateCheckout(ctx, nil, []string{root}, protocol.MigrateCheckoutPayload{RepoName: "demo", RemoteURL: "git@example.com:o/demo.git"}); other.OK {
		t.Fatalf("other repo %+v", other)
	}
	// An unreachable remote: a new repository that keeps the URL.
	res = migrateCheckout(ctx, nil, []string{root}, protocol.MigrateCheckoutPayload{RepoName: "lost", RemoteURL: filepath.Join(root, "nope.git")})
	if !res.OK || !res.Created || res.CloneError == "" {
		t.Fatalf("create %+v", res)
	}
	if u := gitRun(t, res.Path, "remote", "get-url", "origin"); u != filepath.Join(root, "nope.git") {
		t.Fatalf("origin %q", u)
	}
	// The hub's known checkout is used as it is.
	if known := migrateCheckout(ctx, nil, nil, protocol.MigrateCheckoutPayload{Path: src}); !known.OK || known.Cloned || known.Created {
		t.Fatalf("known %+v", known)
	}
}

func TestMigrateInspectDescribesTheWorkTree(t *testing.T) {
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "demo")
	initTestRepo(t, repo, "main")
	base := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "remote", "add", "origin", "git@example.com:o/demo.git")
	// A linked worktree of the user's own.
	wt := filepath.Join(t.TempDir(), "t-1")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feature/y", wt)
	_ = os.WriteFile(filepath.Join(wt, "c.txt"), []byte("c\n"), 0o644)
	gitRun(t, wt, "add", ".")
	gitRun(t, wt, "commit", "-q", "-m", "c")
	_ = os.WriteFile(filepath.Join(wt, "u.txt"), []byte("u\n"), 0o644)

	res := migrateInspect(ctx, nil, protocol.MigrateInspectPayload{Dir: wt, BaseSHA: base})
	if !res.OK {
		t.Fatal(res.Error)
	}
	real, _ := filepath.EvalSymlinks(repo)
	if res.Checkout != real || res.RepoName != "demo" || res.Branch != "feature/y" || res.RemoteURL != "git@example.com:o/demo.git" || res.Commits != 1 {
		t.Fatalf("inspect %+v", res)
	}
	if !slices.Equal(res.Committed, []protocol.MigrateFile{{Path: "c.txt", Status: "A"}}) ||
		!slices.Equal(res.Uncommitted, []protocol.MigrateFile{{Path: "u.txt", Status: "??"}}) {
		t.Fatalf("files %+v / %+v", res.Committed, res.Uncommitted)
	}

	// A checkout Syre made: its repository is its source, its remote origin (never
	// syre-local), its name the checkout's.
	co, err := gitutil.CreateCheckout(ctx, gitutil.CheckoutSpec{Source: repo, Path: gitutil.CheckoutPath(t.TempDir(), "i9", "demo"), Branch: "syre/i9"})
	if err != nil {
		t.Fatal(err)
	}
	res = migrateInspect(ctx, nil, protocol.MigrateInspectPayload{Dir: co.Path, BaseSHA: base})
	if !res.OK || !migrateSameDir(res.Checkout, repo) || res.RepoName != "demo" || res.Branch != "syre/i9" || res.RemoteURL != "git@example.com:o/demo.git" {
		t.Fatalf("inspect of a checkout %+v", res)
	}
}
