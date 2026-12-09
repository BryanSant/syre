package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// An update made from a snapshot the scheduler's claim overtook must not write the
// snapshot's status back over the claim (it used to leave a ready issue holding a lease:
// not dispatchable, not expirable).
func TestUpdateIssueFromStaleSnapshotIsRefused(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Raced", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w1", "task-1", time.Now().UTC(), time.Hour); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	snapshot.Title = "Renamed"
	if _, err := st.UpdateIssue(ctx, snapshot); !errors.Is(err, store.ErrStale) {
		t.Fatalf("UpdateIssue from a stale snapshot: err = %v, want ErrStale", err)
	}
	got, err := st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.IssueStatusRunning || got.Lease == nil || got.Title != "Raced" {
		t.Fatalf("the claim was overwritten: status=%s lease=%v title=%q", got.Status, got.Lease, got.Title)
	}
}

// MutateIssue re-applies its change over a claim that landed between its read and its
// write, so the change lands and the claim survives.
func TestMutateIssueReappliesOverARacingClaim(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	proj, repo := setupIssueLeaseFixture(t, st, false)
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Raced", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	updated, wrote, err := store.MutateIssue(ctx, st, tk.ID, func(cur *store.Issue) (bool, error) {
		calls++
		if calls == 1 {
			if _, ok, err := st.ClaimIssue(ctx, tk.ID, "w1", "task-1", time.Now().UTC(), time.Hour); err != nil || !ok {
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
