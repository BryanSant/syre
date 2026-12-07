package chat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

func snapGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func snapRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	snapGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snapGit(t, dir, "add", "-A")
	snapGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

type snapRecords struct {
	mu   sync.Mutex
	recs []protocol.TurnSnapshot
}

func (r *snapRecords) add(s protocol.TurnSnapshot) {
	r.mu.Lock()
	r.recs = append(r.recs, s)
	r.mu.Unlock()
}

func (r *snapRecords) wait(t *testing.T, n int) []protocol.TurnSnapshot {
	t.Helper()
	waitUntil(t, "turn snapshot records", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.recs) >= n
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.TurnSnapshot(nil), r.recs...)
}

// A chat with a snapshot spec snapshots its checkout as each turn starts and ends: the
// first turn's before is HEAD (a clean tree), its after holds the agent's edits; the
// next turn's before reuses that commit; a turn without a seq, and a chat without a
// spec, take none. The user's worktree is never touched.
func TestManagerTurnSnapshots(t *testing.T) {
	recs := &snapRecords{}
	tm := newTestManager(t, func(o *ManagerOptions) { o.OnTurnSnapshot = recs.add })
	repo := snapRepo(t)
	head := snapGit(t, repo, "rev-parse", "HEAD")
	spec := &protocol.TurnSnapshotSpec{ChatSID: "c1abc", Repos: []protocol.SnapshotRepo{{RepoID: "r1", Repo: "my api", Dir: repo}}}
	tm.Open(protocol.AgentChatOpen{ChatID: "c1", Agent: MockAgent, Cwd: repo, Snapshots: spec})

	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t1", TurnSeq: 1, Text: "mock_write src/new.go package src\nmock_write a.txt changed"})
	_, end := tm.col.waitFor(t, 0, "turn 1 end", kind(protocol.EventTurnEnd))
	got := recs.wait(t, 1)
	r := got[0]
	if r.ChatID != "c1" || r.ChatSID != "c1abc" || r.TurnID != "t1" || r.Seq != 1 || len(r.Repos) != 1 {
		t.Fatalf("record %+v", r)
	}
	rs := r.Repos[0]
	wantRef, _ := gitutil.TurnRef("c1abc", 1, "my-api", gitutil.SnapshotTurnAfter)
	if rs.Before != head || rs.BeforeHead != head || rs.AfterHead != head || rs.After == head || rs.AfterRef != wantRef || rs.RepoID != "r1" || rs.Error != "" {
		t.Fatalf("repo snapshot %+v (HEAD %s)", rs, head)
	}
	if files := snapGit(t, repo, "ls-tree", "-r", "--name-only", rs.After); !strings.Contains(files, "src/new.go") {
		t.Fatalf("the after snapshot lacks the new file:\n%s", files)
	}
	if got := snapGit(t, repo, "rev-parse", rs.AfterRef); got != rs.After {
		t.Fatalf("after ref %s", got)
	}
	if st := snapGit(t, repo, "status", "--porcelain"); !strings.Contains(st, "?? src/") || !strings.Contains(st, "M a.txt") {
		t.Fatalf("the worktree changed: %s", st)
	}

	// The next turn starts where the last ended: no new commit for its before.
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t2", TurnSeq: 2, Text: "mock_delete a.txt"})
	tm.col.waitFor(t, end+1, "turn 2 end", kind(protocol.EventTurnEnd))
	got = recs.wait(t, 2)
	r2 := got[1].Repos[0]
	if r2.Before != rs.After || r2.After == r2.Before || r2.Error != "" {
		t.Fatalf("turn 2 %+v (turn 1 after %s)", r2, rs.After)
	}
	if files := snapGit(t, repo, "ls-tree", "-r", "--name-only", r2.After); strings.Contains(files, "a.txt") {
		t.Fatalf("the deletion is not in the snapshot:\n%s", files)
	}

	// No seq: no snapshot.
	n := len(tm.col.all())
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c1", TurnID: "t3", Text: "hello"})
	tm.col.waitFor(t, n, "turn 3 end", kind(protocol.EventTurnEnd))
	time.Sleep(50 * time.Millisecond)
	if len(recs.wait(t, 2)) != 2 {
		t.Fatal("a turn without a seq was snapshotted")
	}
}

// A checkout Syre made (an issue chat's binding) is snapshotted by its repo name, with the
// checkout's base, and is its own repository: the refs live in it, never in the
// repository it was cloned from. A turn the agent fails records its after snapshot too.
func TestManagerTurnSnapshotsManagedWorktree(t *testing.T) {
	recs := &snapRecords{}
	clone := snapRepo(t)
	co, err := gitutil.CreateCheckout(context.Background(), gitutil.CheckoutSpec{Source: clone, Path: gitutil.CheckoutPath(t.TempDir(), "issue-x", "api"), Branch: "syre/issue-x"})
	if err != nil {
		t.Fatal(err)
	}
	wt, base := co.Path, co.BaseSHA
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.OnTurnSnapshot = recs.add
		o.ProvisionBindings = func(context.Context, string, string, []protocol.TaskRepoBinding) (ProvisionedWorktrees, error) {
			return ProvisionedWorktrees{Workdir: wt, Worktrees: []protocol.TaskWorktree{{RepoName: "api", CheckoutPath: clone, WorktreePath: wt, BaseSHA: base}}}, nil
		}
	})
	spec := &protocol.TurnSnapshotSpec{ChatSID: "c2abc", Repos: []protocol.SnapshotRepo{{RepoID: "r1", Repo: "api"}, {RepoID: "r2", Repo: "web"}}}
	tm.Open(protocol.AgentChatOpen{ChatID: "c2", Agent: MockAgent, Cwd: wt, Snapshots: spec, Bindings: []protocol.TaskRepoBinding{{RepoName: "api"}}})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c2", TurnID: "t1", TurnSeq: 4, Text: "mock_write x.txt x\n" + MockCrash})
	tm.col.waitFor(t, 0, "turn end or error", func(e protocol.AgentChatEvent) bool {
		return e.Kind == protocol.EventTurnEnd || e.Kind == protocol.EventError
	})
	r := recs.wait(t, 1)[0]
	if len(r.Repos) != 1 { // web has no worktree on this chat
		t.Fatalf("repos %+v", r.Repos)
	}
	rs := r.Repos[0]
	if rs.Repo != "api" || rs.Checkout != wt || rs.Worktree != wt || rs.Base != base || rs.Before != base || rs.After == "" {
		t.Fatalf("managed snapshot %+v", rs)
	}
	if got := snapGit(t, wt, "rev-parse", rs.AfterRef); got != rs.After {
		t.Fatalf("the checkout's ref %s", got)
	}
	if refs := snapGit(t, clone, "for-each-ref", "refs/syre/"); refs != "" {
		t.Fatalf("the source has the checkout's refs:\n%s", refs)
	}
}

// A snapshot that runs out of its budget records no snapshot and the turn goes on.
func TestManagerTurnSnapshotBudget(t *testing.T) {
	recs := &snapRecords{}
	tm := newTestManager(t, func(o *ManagerOptions) {
		o.OnTurnSnapshot = recs.add
		o.SnapshotBudget = time.Nanosecond
	})
	repo := snapRepo(t)
	tm.Open(protocol.AgentChatOpen{ChatID: "c3", Agent: MockAgent, Cwd: repo,
		Snapshots: &protocol.TurnSnapshotSpec{ChatSID: "c3abc", Repos: []protocol.SnapshotRepo{{RepoID: "r1", Repo: "api", Dir: repo}}}})
	tm.Prompt(protocol.AgentChatPrompt{ChatID: "c3", TurnID: "t1", TurnSeq: 1, Text: "mock_write b.txt b"})
	ev, _ := tm.col.waitFor(t, 0, "turn end", kind(protocol.EventTurnEnd))
	if ev.StopReason != protocol.StopEndTurn {
		t.Fatalf("turn %+v", ev)
	}
	rs := recs.wait(t, 1)[0].Repos[0]
	if rs.Before != "" || rs.After != "" || !strings.Contains(rs.Error, "no snapshot") {
		t.Fatalf("over budget: %+v", rs)
	}
}
