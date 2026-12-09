package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// A passive process's cwd is resolved once, not on every scan.
func TestPassiveScanResolvesCwdOnce(t *testing.T) {
	disc := NewSessionDiscovery(t.TempDir(), nil, func(protocol.ExternalSessionPayload) {})
	calls := 0
	disc.resolveCwd = func(context.Context, int) string { calls++; return "/repo" }
	procs := []psEntry{{pid: 7100, ppid: 1, comm: "codex"}}
	for range 3 {
		disc.scanProcessList(context.Background(), procs)
	}
	if calls != 1 {
		t.Fatalf("cwd resolved %d times over three scans, want once", calls)
	}
	// A new process on the same PID is resolved again.
	disc.scanProcessList(context.Background(), []psEntry{{pid: 7100, ppid: 1, comm: "claude"}})
	if calls != 2 {
		t.Fatalf("a reused PID's cwd was not resolved again (%d calls)", calls)
	}
}

// gitBranchOf reads what git rev-parse --abbrev-ref HEAD prints, without running git: in
// a repository, a subfolder, a linked worktree, detached, and outside any repository.
func TestGitBranchOfMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := initGitRepo(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	git(repo, "checkout", "-q", "-b", "feature/x")
	wt := filepath.Join(t.TempDir(), "wt")
	git(repo, "worktree", "add", "-q", "-b", "syre/wt", wt)
	detached := filepath.Join(t.TempDir(), "det")
	git(repo, "worktree", "add", "-q", "--detach", detached)

	for _, dir := range []string{repo, sub, wt, detached} {
		if got, want := gitBranchOf(dir), git(dir, "rev-parse", "--abbrev-ref", "HEAD"); got != want {
			t.Errorf("gitBranchOf(%s) = %q, git says %q", dir, got, want)
		}
	}
	if got := gitBranchOf(t.TempDir()); got != "" {
		t.Errorf("outside a repository = %q", got)
	}
}
