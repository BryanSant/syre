package sqlite

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func setupIssueLeaseFixture(t *testing.T, st *SQLiteStore, optimistic bool) (store.Project, store.Repo) {
	t.Helper()
	ctx := context.Background()
	opt := optimistic
	name := "AutopilotProj-strict"
	if optimistic {
		name = "AutopilotProj-opt"
	}
	proj := store.Project{
		Name:      name,
		Autopilot: true,
		Autonomy:  store.AutonomyPolicy{OptimisticChaining: &opt},
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	projs, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proj = projs[len(projs)-1]
	if err := st.CreateRepo(ctx, store.Repo{
		ProjectIDs: []string{proj.ID},
		Name:       "api",
		RemoteURL:  "https://github.com/acme/api-" + proj.ID + ".git",
	}); err != nil {
		t.Fatal(err)
	}
	repos, err := st.ListRepos(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	return proj, repos[0]
}

func TestClaimIssueConcurrentSingleWinner(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)

	tk, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Race issue",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	const goroutines = 32
	now := time.Now().UTC().Truncate(time.Second)
	var (
		wg      sync.WaitGroup
		winners atomic.Int32
		winnerW atomic.Value
	)
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		wid := fmt.Sprintf("worker-%02d", i)
		tid := fmt.Sprintf("task-%02d", i)
		go func() {
			defer wg.Done()
			<-start
			claimed, ok, err := st.ClaimIssue(ctx, tk.ID, wid, tid, now, 10*time.Minute)
			if err != nil {
				t.Errorf("ClaimIssue(%s) err = %v", wid, err)
				return
			}
			if ok {
				winners.Add(1)
				winnerW.Store(wid)
				if claimed.Status != store.IssueStatusRunning || claimed.Lease == nil || claimed.Lease.WorkerID != wid || claimed.Lease.TaskID != tid {
					t.Errorf("unexpected claimed issue: %+v", claimed)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("expected exactly 1 winner, got %d", got)
	}
	gotTk, err := st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotTk.Status != store.IssueStatusRunning || gotTk.Lease == nil || gotTk.Lease.WorkerID != winnerW.Load().(string) {
		t.Fatalf("persisted issue mismatch: %+v", gotTk)
	}
	if !gotTk.Lease.ExpiresAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("expires_at = %v, want %v", gotTk.Lease.ExpiresAt, now.Add(10*time.Minute))
	}
}

func TestDispatchableBlockersAndOptimisticChaining(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Project 1: optimistic_chaining = false
	pStrict, rStrict := setupIssueLeaseFixture(t, st, false)
	blocker, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: pStrict.ID, Kind: store.IssueKindFeature, Title: "Blocker", Status: store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	dependent, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: pStrict.ID, Kind: store.IssueKindFeature, Title: "Dependent", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Issue with no repo binding is never dispatchable.
	unbound, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: pStrict.ID, Kind: store.IssueKindFeature, Title: "Unbound", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = unbound
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: dependent.ID, RepoID: rStrict.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddIssueEdge(ctx, dependent.ID, blocker.ID); err != nil {
		t.Fatal(err)
	}

	// While blocker is running, dependent is not dispatchable.
	list, err := st.ListDispatchableIssues(ctx, pStrict.ID, 10)
	if err != nil || len(list) != 0 {
		t.Fatalf("expected 0 dispatchable while blocker running, got %d (%v)", len(list), err)
	}
	if _, ok, err := st.ClaimIssue(ctx, dependent.ID, "w1", "t1", time.Now().UTC(), 5*time.Minute); err != nil || ok {
		t.Fatalf("blocked issue must not be claimable: ok=%v err=%v", ok, err)
	}

	// Move blocker to review: still blocked when optimistic_chaining=false.
	blocker.Status = store.IssueStatusReview
	if blocker, err = st.UpdateIssue(ctx, blocker); err != nil {
		t.Fatal(err)
	}
	list, err = st.ListDispatchableIssues(ctx, pStrict.ID, 10)
	if err != nil || len(list) != 0 {
		t.Fatalf("expected 0 dispatchable while blocker in review (strict), got %d (%v)", len(list), err)
	}

	// Move blocker to done: now dependent is dispatchable and claimable.
	blocker.Status = store.IssueStatusDone
	if blocker, err = st.UpdateIssue(ctx, blocker); err != nil {
		t.Fatal(err)
	}
	list, err = st.ListDispatchableIssues(ctx, pStrict.ID, 10)
	if err != nil || len(list) != 1 || list[0].ID != dependent.ID {
		t.Fatalf("expected dependent dispatchable once blocker done, got %+v (%v)", list, err)
	}

	// Project 2: optimistic_chaining = true
	pOpt, rOpt := setupIssueLeaseFixture(t, st, true)
	optBlocker, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: pOpt.ID, Kind: store.IssueKindFeature, Title: "OptBlocker", Status: store.IssueStatusReview,
	})
	if err != nil {
		t.Fatal(err)
	}
	optDep, err := st.CreateIssue(ctx, store.Issue{
		ProjectID: pOpt.ID, Kind: store.IssueKindFeature, Title: "OptDependent", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: optDep.ID, RepoID: rOpt.ID}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddIssueEdge(ctx, optDep.ID, optBlocker.ID); err != nil {
		t.Fatal(err)
	}
	// A blocker whose latest run changed .syre/ waits for a person's Approve: optimistic
	// chaining does not build on it.
	optBlocker.SyreChanged = true
	if optBlocker, err = st.UpdateIssue(ctx, optBlocker); err != nil || !optBlocker.SyreChanged {
		t.Fatalf("syre_changed not stored: %+v (%v)", optBlocker, err)
	}
	list, err = st.ListDispatchableIssues(ctx, pOpt.ID, 10)
	if err != nil || len(list) != 0 {
		t.Fatalf("a review blocker that changed .syre/ must still block, got %+v (%v)", list, err)
	}
	if _, ok, err := st.ClaimIssue(ctx, optDep.ID, "w1", "t-opt0", time.Now().UTC(), 5*time.Minute); err != nil || ok {
		t.Fatalf("blocked issue must not be claimable: ok=%v err=%v", ok, err)
	}
	optBlocker.SyreChanged = false
	if _, err := st.UpdateIssue(ctx, optBlocker); err != nil {
		t.Fatal(err)
	}
	list, err = st.ListDispatchableIssues(ctx, pOpt.ID, 10)
	if err != nil || len(list) != 1 || list[0].ID != optDep.ID {
		t.Fatalf("expected optimistic chaining to unblock review blocker, got %+v (%v)", list, err)
	}
	if _, ok, err := st.ClaimIssue(ctx, optDep.ID, "w1", "t-opt", time.Now().UTC(), 5*time.Minute); err != nil || !ok {
		t.Fatalf("expected ClaimIssue to succeed under optimistic chaining: ok=%v err=%v", ok, err)
	}
}

func TestListDispatchableOrderAndHolds(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mk := func(title, prio string, offset time.Duration) store.Issue {
		tk, err := st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Priority: prio, Status: store.IssueStatusReady, CreatedAt: base.Add(offset),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	tP2Old := mk("P2 old", "P2", 0)
	tP0Late := mk("P0 late", "P0", 2*time.Minute)
	tP0Early := mk("P0 early", "P0", 1*time.Minute)
	tP1 := mk("P1", "P1", 30*time.Second)

	list, err := st.ListDispatchableIssues(ctx, proj.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{tP0Early.ID, tP0Late.ID, tP1.ID, tP2Old.ID}
	if len(list) != len(want) {
		t.Fatalf("len = %d, want %d", len(list), len(want))
	}
	for i, id := range want {
		if list[i].ID != id {
			t.Fatalf("index %d: got %s (%s), want %s", i, list[i].ID, list[i].Title, id)
		}
	}

	// Machine hold blocks ClaimIssue for that worker.
	if _, err := st.CreateHold(ctx, store.Hold{
		ScopeKind: store.HoldScopeMachine, WorkerID: "w-held", Summary: "maintenance",
		Cause: store.Cause{Actor: store.ActorUser, Confidence: store.ConfidenceCertain},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimIssue(ctx, tP0Early.ID, "w-held", "task-1", base, 5*time.Minute); err != nil || ok {
		t.Fatalf("ClaimIssue must reject held worker: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.ClaimIssue(ctx, tP0Early.ID, "w-free", "task-1", base, 5*time.Minute); err != nil || !ok {
		t.Fatalf("ClaimIssue should succeed on unheld worker: ok=%v err=%v", ok, err)
	}
}

func TestRenewAndExpireLeases(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)

	mk := func(title, orphan string) store.Issue {
		tk, err := st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Status: store.IssueStatusReady, OrphanPolicy: orphan,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	tkRequeue := mk("Requeue on expiry", store.IssueOrphanPolicyRequeue)
	tkFail := mk("Fail on expiry", store.IssueOrphanPolicyFail)
	tkRenewed := mk("Renewed", store.IssueOrphanPolicyRequeue)

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		tk  store.Issue
		tid string
	}{
		{tkRequeue, "task-req"},
		{tkFail, "task-fail"},
		{tkRenewed, "task-ren"},
	} {
		if _, ok, err := st.ClaimIssue(ctx, tc.tk.ID, "w1", tc.tid, t0, 5*time.Minute); err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", tc.tk.Title, ok, err)
		}
	}

	// Renew only tkRenewed at t0+4m for another 5m (expires at t0+9m).
	t1 := t0.Add(4 * time.Minute)
	n, err := st.RenewLeases(ctx, "w1", []string{tkRenewed.ID}, t1, 5*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("RenewLeases = %d, %v; want 1", n, err)
	}
	// Wrong worker cannot renew.
	n, err = st.RenewLeases(ctx, "w-other", []string{tkRequeue.ID}, t1, 5*time.Minute)
	if err != nil || n != 0 {
		t.Fatalf("RenewLeases(wrong worker) = %d, %v; want 0", n, err)
	}

	// At t0+6m, tkRequeue and tkFail expire; tkRenewed remains running.
	expired, err := st.ExpireLeases(ctx, t0.Add(6*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 2 {
		t.Fatalf("expected 2 expired leases, got %d: %+v", len(expired), expired)
	}
	gotReq, _ := st.GetIssue(ctx, tkRequeue.ID)
	if gotReq.Status != store.IssueStatusReady || gotReq.Lease != nil {
		t.Fatalf("requeue-policy issue should be ready with nil lease: %+v", gotReq)
	}
	gotFail, _ := st.GetIssue(ctx, tkFail.ID)
	if gotFail.Status != store.IssueStatusFailed || gotFail.Lease != nil {
		t.Fatalf("fail-policy issue should be failed with nil lease: %+v", gotFail)
	}
	gotRen, _ := st.GetIssue(ctx, tkRenewed.ID)
	if gotRen.Status != store.IssueStatusRunning || gotRen.Lease == nil || !gotRen.Lease.ExpiresAt.Equal(t1.Add(5*time.Minute)) {
		t.Fatalf("renewed issue should still be running with extended lease: %+v", gotRen)
	}
}

// A run that ended releases the issue only while its own task still holds the lease: a
// migration that took the lease for the task carrying the work on keeps it (the hub
// handles a run's end some time after it read the lease).
func TestReleaseIssueFromTaskLeavesAnotherTasksLease(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Moved while its run failed", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w-small", "task-old", now, 5*time.Minute); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, ok, err := st.MoveIssueLease(ctx, tk.ID, "task-old", "w-big", "task-new", store.IssueStatusRunning, now, 5*time.Minute); err != nil || !ok {
		t.Fatalf("move: %v %v", ok, err)
	}

	// The old run's end: nothing changes.
	got, changed, err := st.ReleaseIssueFromTask(ctx, tk.ID, "task-old", store.IssueStatusReady)
	if err != nil || changed || got.Status != store.IssueStatusRunning || got.Lease == nil || got.Lease.TaskID != "task-new" {
		t.Fatalf("old run's release: changed=%v status=%s lease=%+v err=%v", changed, got.Status, got.Lease, err)
	}
	// The new run's end releases it.
	got, changed, err = st.ReleaseIssueFromTask(ctx, tk.ID, "task-new", store.IssueStatusReview)
	if err != nil || !changed || got.Status != store.IssueStatusReview || got.Lease != nil {
		t.Fatalf("new run's release: changed=%v status=%s lease=%+v err=%v", changed, got.Status, got.Lease, err)
	}
	// With no lease left, a run's end still sets the status (a follow-up turn from review).
	if got, changed, err = st.ReleaseIssueFromTask(ctx, tk.ID, "task-new", store.IssueStatusFailed); err != nil || !changed || got.Status != store.IssueStatusFailed {
		t.Fatalf("unleased release: changed=%v status=%s err=%v", changed, got.Status, err)
	}
	// ReleaseIssue releases whoever holds the lease.
	if _, _, err := st.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w-small", "task-3", now, 5*time.Minute); err != nil || !ok {
		t.Fatalf("claim again: %v %v", ok, err)
	}
	if got, changed, err = st.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady); err != nil || !changed || got.Lease != nil {
		t.Fatalf("unconditional release: changed=%v lease=%+v err=%v", changed, got.Lease, err)
	}
}

// A fleet run's late end leaves an external agent's lease alone: an external lease has
// no task, so it is never the ending run's to release.
func TestReleaseIssueFromTaskLeavesExternalLease(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, _ := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Taken by an external agent", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimIssueExternal(ctx, tk.ID, "agent/claude", "sess-1", false, time.Now().UTC(), 5*time.Minute); err != nil || !ok {
		t.Fatalf("external claim: %v %v", ok, err)
	}
	got, changed, err := st.ReleaseIssueFromTask(ctx, tk.ID, "task-old", store.IssueStatusFailed)
	if err != nil || changed || got.Status != store.IssueStatusRunning || got.Lease == nil || got.Lease.SessionID != "sess-1" {
		t.Fatalf("late fleet release: changed=%v status=%s lease=%+v err=%v", changed, got.Status, got.Lease, err)
	}
}

// An expiry whose history row cannot be written fails as a whole: the issue keeps its
// lease rather than being requeued without a lease_expired record.
func TestExpireLeasesFailsWhenHistoryInsertFails(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Expires", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w1", "task-1", t0, time.Minute); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := st.db.ExecContext(ctx, `ALTER TABLE issue_events RENAME TO issue_events_gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExpireLeases(ctx, t0.Add(time.Hour)); err == nil {
		t.Fatal("ExpireLeases succeeded without writing its history")
	}
	got, err := st.GetIssue(ctx, tk.ID)
	if err != nil || got.Status != store.IssueStatusRunning || got.Lease == nil {
		t.Fatalf("issue after a failed expiry: status=%s lease=%+v err=%v", got.Status, got.Lease, err)
	}
}

// Only due checkouts on the given machines are listed: a done or deleted issue's at once,
// a failed or canceled one's after retention, never an open issue's or an offline
// machine's, so those never crowd the due ones out of the page.
func TestListTasksPendingCheckoutCleanupOnlyDue(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, _ := setupIssueLeaseFixture(t, st, false)
	for _, w := range []string{"w1", "w2"} {
		if err := st.UpsertWorker(ctx, store.Worker{ID: w, Name: w, Status: "online"}); err != nil {
			t.Fatal(err)
		}
	}
	mk := func(id, worker string, status store.IssueStatus) {
		t.Helper()
		tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: id, Status: status})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.CreateTask(ctx, store.Task{ID: id, SID: id, WorkerID: worker, Agent: "mock", Prompt: "p", IssueID: tk.ID}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateTaskCheckouts(ctx, id, []store.TaskCheckout{{RepoName: "api", Path: "/w/" + id}}); err != nil {
			t.Fatal(err)
		}
	}
	mk("t-open", "w1", store.IssueStatusRunning)
	mk("t-offline", "w2", store.IssueStatusDone)
	mk("t-failed", "w1", store.IssueStatusFailed)
	mk("t-done", "w1", store.IssueStatusDone)
	names := func(expiredBefore time.Time) string {
		t.Helper()
		ts, err := st.ListTasksPendingCheckoutCleanup(ctx, []string{"w1"}, expiredBefore, 1)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, x := range ts {
			out += x.ID + " "
		}
		return out
	}
	// A page of one: the open issue's and the offline machine's older tasks don't take it.
	if got := names(time.Now().Add(-time.Hour)); got != "t-done " {
		t.Fatalf("before retention: %q, want t-done", got)
	}
	if got := names(time.Now().Add(time.Hour)); got != "t-failed " {
		t.Fatalf("after retention: %q, want t-failed", got)
	}
	if ts, err := st.ListTasksPendingCheckoutCleanup(ctx, nil, time.Now(), 10); err != nil || len(ts) != 0 {
		t.Fatalf("no machines: %v %v", ts, err)
	}
}
