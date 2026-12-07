package epicsql_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/epic/epicsql"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// A new head of the default branch is one sync per epic, repo and head: a repeat returns
// it as it is, and a newer head supersedes the older ones not merged yet.
func TestQueueSync(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := epicsql.New(db.DB())
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	queue := func(id, head string, at time.Time) epic.Sync {
		t.Helper()
		sy, err := st.QueueSync(ctx, epic.Sync{ID: id, EpicID: "e1", ProjectID: "p1", RepoID: "r1", Repo: "app", Branch: "main", Head: head,
			State: epic.SyncPending, CreatedAt: at, UpdatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return sy
	}
	a := queue("s1", "aaaa", t0)
	if a.ID != "s1" || a.State != epic.SyncPending {
		t.Fatalf("queued %+v", a)
	}
	if again := queue("s1-again", "aaaa", t0.Add(time.Second)); again.ID != "s1" {
		t.Fatalf("a repeated head made %+v", again)
	}
	a.State, a.Error, a.UpdatedAt = epic.SyncFailed, "no machine has it", t0.Add(time.Minute)
	if err := st.PutSync(ctx, a); err != nil {
		t.Fatal(err)
	}
	merged := queue("s2", "bbbb", t0.Add(2*time.Minute))
	merged.State, merged.Commit, merged.UpdatedAt = epic.SyncMerged, "tip1", t0.Add(3*time.Minute)
	if err := st.PutSync(ctx, merged); err != nil {
		t.Fatal(err)
	}
	queue("s3", "cccc", t0.Add(4*time.Minute))
	queue("s4", "dddd", t0.Add(5*time.Minute))
	syncs, err := st.Syncs(ctx, "e1")
	if err != nil {
		t.Fatal(err)
	}
	var got []epic.SyncState
	for _, sy := range syncs {
		got = append(got, sy.State)
	}
	want := []epic.SyncState{epic.SyncSuperseded, epic.SyncMerged, epic.SyncSuperseded, epic.SyncPending}
	if len(got) != len(want) {
		t.Fatalf("syncs %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("syncs %v, want %v", got, want)
		}
	}
	if epics, err := st.Epics(ctx); err != nil || len(epics) != 1 || epics[0] != "e1" {
		t.Fatalf("epics with a pending sync %v %v", epics, err)
	}
	if err := st.DeleteRepo(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if syncs, _ := st.Syncs(ctx, "e1"); len(syncs) != 0 {
		t.Fatalf("syncs after the repo's deletion %+v", syncs)
	}
}
