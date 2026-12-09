package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

var errIssueUnreadable = errors.New("issue row unreadable")

// packetFailStore cannot read an issue once the scheduler has claimed it, so its
// dispatch packet cannot be compiled.
type packetFailStore struct {
	store.Store
	claimed atomic.Bool
}

func (s *packetFailStore) ClaimIssue(ctx context.Context, issueID, workerID, taskID string, now time.Time, ttl time.Duration) (store.Issue, bool, error) {
	tk, ok, err := s.Store.ClaimIssue(ctx, issueID, workerID, taskID, now, ttl)
	if ok {
		s.claimed.Store(true)
	}
	return tk, ok, err
}

func (s *packetFailStore) GetIssue(ctx context.Context, id string) (store.Issue, error) {
	if s.claimed.Load() {
		return store.Issue{}, errIssueUnreadable
	}
	return s.Store.GetIssue(ctx, id)
}

// An issue whose dispatch packet cannot be compiled goes back to ready and says why it
// waits, rather than being logged as placed.
func TestIssueWhosePacketFailsWaitsWithAReason(t *testing.T) {
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	fs := &packetFailStore{Store: st}
	h := NewHub(fs, nil)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(sctx)
		_ = st.Close()
	})
	proj := store.Project{ID: "proj-pk", Name: "Packets", Autopilot: true}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRepo(ctx, store.Repo{ID: "repo-pk", ProjectIDs: []string{proj.ID}, Name: "pk", RemoteURL: "https://example.com/pk.git", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Packet", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: "repo-pk"}); err != nil {
		t.Fatal(err)
	}
	wk := store.Worker{ID: "w-pk", Name: "pk-box", OS: "linux", Arch: "amd64", Isolation: "host", PermissionMode: protocol.PermissionFullAccess,
		Agents: []string{"claude"}, Status: store.WorkerOnline, LastSeenAt: time.Now().UTC()}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSettings(ctx, map[string]string{"default_agent": "claude"}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.workers[wk.ID] = &workerConn{id: wk.ID}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		delete(h.workers, wk.ID)
		h.mu.Unlock()
	})

	var waits []placementWait
	h.scheduleDispatchableIssues(ctx, &waits)
	if !fs.claimed.Load() {
		t.Fatal("the scheduler never claimed the issue")
	}
	got, err := st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.IssueStatusReady || got.Lease != nil {
		t.Errorf("issue status %s lease %+v; want ready and unleased", got.Status, got.Lease)
	}
	h.waiting.mu.Lock()
	why := h.waiting.last["issue:"+tk.ID]
	h.waiting.mu.Unlock()
	if !strings.Contains(why, "dispatch packet") || !strings.Contains(why, errIssueUnreadable.Error()) {
		t.Errorf("waiting reason %q; want the packet failure", why)
	}
}
