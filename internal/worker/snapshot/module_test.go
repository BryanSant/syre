package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

type fakeHost struct{ state, root string }

func (h fakeHost) Send(string, any) {}
func (h fakeHost) Upload(context.Context, string, string, string, string, int64) error {
	return errors.New("not in this test")
}

func (h fakeHost) Download(context.Context, string, string, string) (int64, error) {
	return 0, errors.New("not in this test")
}
func (h fakeHost) StateDir() string                       { return h.state }
func (h fakeHost) WorkdirRoot() (string, error)           { return h.root, nil }
func (h fakeHost) ValidateDir(dir string) (string, error) { return dir, nil }
func (h fakeHost) Clone(context.Context, string, string, bool) error {
	return errors.New("not in this test")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func sourceRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "a.txt")
	git(t, dir, "commit", "-q", "-m", "one")
	return dir, git(t, dir, "rev-parse", "HEAD")
}

// Hub-sent operation ids name bundle files: one that leaves the bundle folder is refused.
func TestOperationIDsThatLeaveTheBundleFolderAreRefused(t *testing.T) {
	m := &Module{host: fakeHost{state: t.TempDir(), root: t.TempDir()}}
	bad := "../../escape"
	if res := m.pull(context.Background(), protocol.SnapshotPull{PullID: bad, Checkout: t.TempDir()}); !strings.Contains(res.Error, "operation id") || res.Gone {
		t.Fatalf("pull: %+v", res)
	}
	if res := m.capture(context.Background(), bad, protocol.SnapshotCaptureRepo{Repo: "a", Dir: t.TempDir()}); !strings.Contains(res.Error, "operation id") {
		t.Fatalf("capture: %+v", res)
	}
	if err := m.fetch(context.Background(), bad, t.TempDir(), protocol.SnapshotBundle{}); err == nil || !strings.Contains(err.Error(), "operation id") {
		t.Fatalf("fetch: %v", err)
	}
}

// A restore that fails at a later repo still says where a reused checkout's uncommitted
// work was stashed: the reused checkout is not put back.
func TestCheckoutsAbortKeepsAReusedCheckoutsStash(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	root := t.TempDir()
	m := &Module{host: fakeHost{state: t.TempDir(), root: root}}
	srcA, headA := sourceRepo(t)
	srcB, headB := sourceRepo(t)
	pathA := gitutil.CheckoutPath(root, "fork1", "a")
	if err := gitutil.CheckoutSnapshot(ctx, srcA, pathA, "work", headA); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pathA, "a.txt"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// b's place is taken by a folder that is not a checkout: reusing it fails.
	if err := os.MkdirAll(gitutil.CheckoutPath(root, "fork1", "b"), 0o700); err != nil {
		t.Fatal(err)
	}

	out := m.checkouts(ctx, protocol.SnapshotRestore{OpID: "op1", Dir: "fork1", Repos: []protocol.SnapshotRestoreRepo{
		{Repo: "a", Target: headA, Branch: "work", Source: &protocol.TaskRepoBinding{CheckoutPath: srcA}},
		{Repo: "b", Target: headB, Branch: "work", Source: &protocol.TaskRepoBinding{CheckoutPath: srcB}},
	}})

	if len(out) != 2 || out[1].Error == "" || out[1].Aborted {
		t.Fatalf("b: %+v", out)
	}
	if !out[0].Aborted || !out[0].Reused || out[0].Stashed == "" || out[0].Path != pathA {
		t.Fatalf("a lost its stash: %+v", out[0])
	}
}
