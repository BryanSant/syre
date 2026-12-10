package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

// newRacedIssue creates a ready, repo-bound issue the fleet can claim.
func newRacedIssue(t *testing.T, st *SQLiteStore) store.Issue {
	t.Helper()
	ctx := context.Background()
	proj, repo := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Raced", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// An update made from a snapshot the scheduler's claim overtook must not write the
// snapshot's status back over the claim (it used to leave a ready issue holding a lease:
// not dispatchable, not expirable). The claim lands in the snapshot's own clock tick, so
// the row's updated_at is what the snapshot read: only its version tells them apart.
func TestUpdateIssueFromStaleSnapshotIsRefused(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	snapshot := newRacedIssue(t, st)
	if _, ok, err := st.ClaimIssue(ctx, snapshot.ID, "w1", "task-1", snapshot.UpdatedAt, time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	snapshot.Title = "Renamed"
	if _, err := st.UpdateIssue(ctx, snapshot); !errors.Is(err, store.ErrStale) {
		t.Fatalf("UpdateIssue from a stale snapshot: err = %v, want ErrStale", err)
	}
	got, err := st.GetIssue(ctx, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.IssueStatusRunning || got.Lease == nil || got.Title != "Raced" {
		t.Fatalf("the claim was overwritten: status=%s lease=%v title=%q", got.Status, got.Lease, got.Title)
	}
}

// MutateIssue re-applies its change over a claim that landed between its read and its
// write (in the same clock tick), so the change lands and the claim survives.
func TestMutateIssueReappliesOverARacingClaim(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tk := newRacedIssue(t, st)
	calls := 0
	updated, wrote, err := store.MutateIssue(ctx, st, tk.ID, func(cur *store.Issue) (bool, error) {
		calls++
		if calls == 1 {
			if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w1", "task-1", cur.UpdatedAt, time.Hour); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
		}
		cur.Title = "Renamed"
		return true, nil
	})
	if err != nil || !wrote {
		t.Fatalf("MutateIssue: wrote=%v err=%v", wrote, err)
	}
	if calls != 2 {
		t.Fatalf("fn ran %d times, want 2 (once more after the claim)", calls)
	}
	if updated.Title != "Renamed" || updated.Status != store.IssueStatusRunning || updated.Lease == nil || updated.Lease.TaskID != "task-1" {
		t.Fatalf("after MutateIssue: title=%q status=%s lease=%+v", updated.Title, updated.Status, updated.Lease)
	}
}

// Every statement that writes an issue row moves its version, so an UpdateIssue from a
// snapshot read before it is refused whatever the clock says. Each write is made at the
// snapshot's own updated_at where the store takes a time.
func TestEveryIssueWriteMovesItsVersion(t *testing.T) {
	ctx := context.Background()
	writes := []struct {
		name string
		// prepare runs before the snapshot is read; write is the write under test.
		prepare func(t *testing.T, st *SQLiteStore, tk store.Issue)
		write   func(t *testing.T, st *SQLiteStore, tk store.Issue)
	}{
		{name: "UpdateIssue", write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			tk.Body = "edited"
			if _, err := st.UpdateIssue(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "ClaimIssue", write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w1", "task-1", tk.UpdatedAt, time.Hour); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
		}},
		{name: "ClaimIssueExternal", write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, ok, err := st.ClaimIssueExternal(ctx, tk.ID, "agent/ext", "sess-1", false, tk.UpdatedAt, time.Hour); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
		}},
		{name: "MoveIssueLease", write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, ok, err := st.MoveIssueLease(ctx, tk.ID, "", "w1", "task-1", store.IssueStatusRunning, tk.UpdatedAt, time.Hour); err != nil || !ok {
				t.Fatalf("move lease: %v %v", ok, err)
			}
		}},
		{name: "RenewLeases", prepare: claimFleet, write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if n, err := st.RenewLeases(ctx, "w1", []string{tk.ID}, tk.UpdatedAt, time.Hour); err != nil || n != 1 {
				t.Fatalf("renew: %d %v", n, err)
			}
		}},
		{name: "RenewExternalLease", prepare: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, ok, err := st.ClaimIssueExternal(ctx, tk.ID, "agent/ext", "sess-1", false, tk.UpdatedAt, time.Hour); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
		}, write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if n, err := st.RenewExternalLease(ctx, "sess-1", tk.UpdatedAt, time.Hour); err != nil || n != 1 {
				t.Fatalf("renew: %d %v", n, err)
			}
		}},
		{name: "ReleaseIssue", prepare: claimFleet, write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, changed, err := st.ReleaseIssue(ctx, tk.ID, store.IssueStatusReady); err != nil || !changed {
				t.Fatalf("release: %v %v", changed, err)
			}
		}},
		{name: "ExpireLeases", prepare: claimFleet, write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if out, err := st.ExpireLeases(ctx, tk.Lease.ExpiresAt); err != nil || len(out) != 1 {
				t.Fatalf("expire: %v %v", out, err)
			}
		}},
		{name: "SetIssueQueueRanks", write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, err := st.SetIssueQueueRanks(ctx, map[string]int{tk.ID: 7}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "UpsertAttempt", prepare: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			workerID := ids.UUID()
			if err := st.UpsertWorker(ctx, store.Worker{ID: workerID, Name: "w1", HostGroup: "w1", OS: "linux", Arch: "amd64", Status: "online"}); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateTask(ctx, store.Task{ID: "task-1", WorkerID: workerID, Agent: "claude", Workdir: "/work", Prompt: "p", Status: "running", IssueID: tk.ID}); err != nil {
				t.Fatal(err)
			}
		}, write: func(t *testing.T, st *SQLiteStore, tk store.Issue) {
			if _, err := st.UpsertAttempt(ctx, store.Attempt{IssueID: tk.ID, TaskID: "task-1", Attempt: 3, Status: store.AttemptReview}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			st := openTestStore(t)
			tk := newRacedIssue(t, st)
			if w.prepare != nil {
				w.prepare(t, st, tk)
			}
			snapshot, err := st.GetIssue(ctx, tk.ID)
			if err != nil {
				t.Fatal(err)
			}
			w.write(t, st, snapshot)
			after, err := st.GetIssue(ctx, tk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.Version <= snapshot.Version {
				t.Fatalf("version %d after the write, %d before: it did not move", after.Version, snapshot.Version)
			}
			snapshot.Title = "Renamed"
			if _, err := st.UpdateIssue(ctx, snapshot); !errors.Is(err, store.ErrStale) {
				t.Fatalf("UpdateIssue from the snapshot before %s: err = %v, want ErrStale", w.name, err)
			}
		})
	}
}

// claimFleet leases tk to task-1 on w1 at tk's own updated_at.
func claimFleet(t *testing.T, st *SQLiteStore, tk store.Issue) {
	t.Helper()
	if _, ok, err := st.ClaimIssue(context.Background(), tk.ID, "w1", "task-1", tk.UpdatedAt, time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
}

// Moving an issue to another project moves its subtree with it, and each child's version
// moves too.
func TestMovingAnIssueMovesItsChildrensVersions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, _ := setupIssueLeaseFixture(t, st, false)
	other := store.Project{ID: "proj-other", Name: "Other"}
	if err := st.CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	epic, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Epic"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: "Child"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.GetIssue(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	epic.ProjectID = other.ID
	if _, err := st.UpdateIssue(ctx, epic); err != nil {
		t.Fatal(err)
	}
	snapshot.Title = "Renamed"
	if _, err := st.UpdateIssue(ctx, snapshot); !errors.Is(err, store.ErrStale) {
		t.Fatalf("UpdateIssue of a child from before its parent moved: err = %v, want ErrStale", err)
	}
}
