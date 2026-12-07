package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// TestLiveIssueShedEscalates is the three-shed escalation end to end with real memory
// (opt-in: it eats the host's memory). The issue's verify command is a memory hog, run
// as a guarded session under the host's native guard. Each turn's verify is shed for
// real, the hub requeues the issue after a cooldown, and the third shed hands it to
// the user.
//
//	SYRE_GUARD_LIVE=1 go test -run TestLiveIssueShedEscalates -v -timeout 15m ./internal/controller
func TestLiveIssueShedEscalates(t *testing.T) {
	if os.Getenv("SYRE_GUARD_HOG") == "1" {
		liveHog()
		return
	}
	if os.Getenv("SYRE_GUARD_LIVE") != "1" || runtime.GOOS == "windows" {
		t.Skip("set SYRE_GUARD_LIVE=1 (Linux or macOS) to run the live shed escalation check")
	}
	virt := protocol.Virtualization(os.Getenv("SYRE_GUARD_VIRT"))
	if virt == "" {
		virt = protocol.VirtBareMetal
	}
	var total uint64
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		var kb uint64
		_, _ = fmt.Sscanf(string(raw), "MemTotal: %d kB", &kb)
		total = kb << 10
	}
	if total == 0 {
		t.Skip("no /proc/meminfo")
	}
	prev := guard.Default()
	g := guard.New(guard.Config{Baseline: guard.NewBaseline(total, false, virt)})
	guard.SetDefault(g)
	t.Cleanup(func() { guard.SetDefault(prev) })
	st := g.Status()
	t.Logf("guard %s via %s, reserve %d MiB of %d MiB", st.Mode, st.Mechanism, st.Reserve>>20, st.TotalRAM>>20)

	cs := newChatServer(t)
	ctx := context.Background()
	workdirRoot := t.TempDir()
	repoOrigin := filepath.Join(t.TempDir(), "app-origin")
	initTestGitRepo(t, repoOrigin, "main")
	_, stop := startIssueTestDaemon(t, cs, workdirRoot)
	defer stop()
	cs.h.shedCooldown.period = time.Second // 1, 2, 4 s

	if err := cs.st.CreateProject(ctx, store.Project{Name: "LiveShed", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := cs.st.ListProjects(ctx)
	proj := projs[len(projs)-1]
	if err := cs.st.CreateRepo(ctx, store.Repo{ProjectIDs: []string{proj.ID}, Name: "app", RemoteURL: repoOrigin, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	repos, _ := cs.st.ListRepos(ctx, proj.ID)
	exe, _ := os.Executable()
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Build the thing",
		Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		VerifyCmd: fmt.Sprintf("SYRE_GUARD_HOG=1 %s -test.run '^TestLiveIssueShedEscalates$'", exe),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repos[0].ID, BaseBranch: "main", TargetBranch: "feat/live-shed"}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		cs.h.SchedulePending(ctx)
		cur, _ := cs.st.GetIssue(ctx, tk.ID)
		if cur.Status == store.IssueStatusAwaitingDecision {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	cur, _ := cs.st.GetIssue(ctx, tk.ID)
	rows, _ := cs.st.ListAttempts(ctx, tk.ID, "")
	for _, r := range rows {
		t.Logf("attempt %d: %s", r.Attempt, attemptStatusLabel(r))
	}
	if cur.Status != store.IssueStatusAwaitingDecision {
		t.Fatalf("issue %s after %s, want awaiting_decision", cur.Status, time.Since(start).Round(time.Second))
	}
	if n := cs.h.issueShedCount(ctx, tk.ID); n != shedEscalateAfter {
		t.Fatalf("%d counted sheds, want %d", n, shedEscalateAfter)
	}
	for _, r := range rows {
		if r.FailureCategory != protocol.ErrKindMemoryPressureShed {
			t.Fatalf("attempt %d is %s, want requeued/memory_pressure_shed", r.Attempt, attemptStatusLabel(r))
		}
	}
	t.Logf("three real sheds, then awaiting_decision, in %s", time.Since(start).Round(time.Second))
}

// liveHog fills 128 MiB with incompressible data every 100 ms until it is killed.
func liveHog() {
	var keep [][]uint64
	x := uint64(time.Now().UnixNano()) | 1
	for {
		b := make([]uint64, (128<<20)/8)
		for i := range b {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			b[i] = x
		}
		keep = append(keep, b)
		runtime.KeepAlive(keep)
		time.Sleep(100 * time.Millisecond)
	}
}
