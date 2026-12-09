package controller

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

var errWorkersDown = errors.New("workers table unreadable")

// workersDownStore cannot list the machines.
type workersDownStore struct{ store.Store }

func (workersDownStore) ListWorkers(context.Context) ([]store.Worker, error) {
	return nil, errWorkersDown
}

// A store failure while previewing the queue is the preview's error, not a ready issue
// reported as waiting for an eligible machine.
func TestQueuePreviewReportsAStoreFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := NewHub(workersDownStore{st}, nil)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(sctx)
		_ = st.Close()
	})
	if err := st.CreateRepo(ctx, store.Repo{ID: "repo-q", ProjectIDs: []string{store.DefaultProjectID}, Name: "q", RemoteURL: "https://example.com/q.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: store.DefaultProjectID, Kind: store.IssueKindFeature, Title: "Ready", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: "repo-q"}); err != nil {
		t.Fatal(err)
	}
	items, err := h.buildQueue(ctx, store.DefaultProjectID)
	if !errors.Is(err, errWorkersDown) {
		t.Fatalf("buildQueue = %+v, %v; want the store's error", items, err)
	}
}
