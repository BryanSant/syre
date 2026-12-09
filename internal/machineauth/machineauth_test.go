package machineauth

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

const (
	remoteID = "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a01"
	otherID  = "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a02"
)

// testClock is a settable clock.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) get() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeAudit keeps the recorded events, oldest first.
type fakeAudit struct {
	mu     sync.Mutex
	events []store.AuditEvent
}

func (a *fakeAudit) Record(_ context.Context, e store.AuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
}

// messages are the messages of the recorded events with action.
func (a *fakeAudit) messages(action string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, e := range a.events {
		if e.Action == action {
			out = append(out, e.Message)
		}
	}
	return out
}

type fakeLinks struct{}

func (fakeLinks) Linked(string) bool                 { return false }
func (fakeLinks) DisconnectWith(string, int, string) {}

// fakeHub is a hub with a settable public URL and listen address.
type fakeHub struct {
	public, listen string
}

func (h *fakeHub) NoAuth() bool                              { return false }
func (h *fakeHub) PublicURL() string                         { return h.public }
func (h *fakeHub) ListenAddr() string                        { return h.listen }
func (h *fakeHub) MachineSID(context.Context, string) string { return "" }
func (h *fakeHub) BroadcastMachine(context.Context, string)  {}
func (h *fakeHub) MarkSetupCompleted(context.Context)        {}

// inline runs background work on the caller's goroutine.
type inline struct{}

func (inline) Go(fn func(ctx context.Context)) bool { fn(context.Background()); return true }

// fakeUninstaller records the ssh uninstalls and answers with fn.
type fakeUninstaller struct {
	mu    sync.Mutex
	calls []string
	fn    func(target string) (string, error)
}

func (u *fakeUninstaller) UninstallSSH(_ context.Context, target, workerID string) (string, error) {
	u.mu.Lock()
	u.calls = append(u.calls, target+" "+workerID)
	fn := u.fn
	u.mu.Unlock()
	return fn(target)
}

func (u *fakeUninstaller) UninstallLocal(context.Context, string) (string, error) {
	return "", fmt.Errorf("no local machine in this test")
}

func (u *fakeUninstaller) n() int { u.mu.Lock(); defer u.mu.Unlock(); return len(u.calls) }

type rig struct {
	svc   *Service
	st    store.Store
	audit *fakeAudit
	hub   *fakeHub
	un    *fakeUninstaller
	clock *testClock
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &rig{
		st: st, audit: &fakeAudit{}, hub: &fakeHub{},
		un:    &fakeUninstaller{fn: func(string) (string, error) { return "", nil }},
		clock: &testClock{now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)},
	}
	r.svc = New(Deps{
		Store: st, Links: fakeLinks{}, Audit: r.audit, Hub: r.hub, Background: inline{}, Uninstaller: r.un,
		Now: r.clock.get, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return r
}

func (r *rig) pending(t *testing.T) []PendingRemoval {
	t.Helper()
	list, err := r.svc.Pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// An unreachable ssh machine is retried with backoff until it works; after 30 days
// the hub gives up.
func TestRemoveSSHMachineRetriesWhenUnreachable(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	var mu sync.Mutex
	reachable := false
	r.un.fn = func(target string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if !reachable {
			return "", fmt.Errorf("ssh %s: %w: connect timed out", target, sshutil.ErrUnreachable)
		}
		return "Removed the systemd user unit for box", nil
	}
	ctx := context.Background()
	r.svc.Uninstall(ctx, store.Worker{ID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box"}, false, nil)
	msgs := r.audit.messages(AuditUninstall)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "could not reach it") || !strings.Contains(msgs[0], "retrying") {
		t.Fatalf("audits = %q", msgs)
	}
	if p := r.pending(t); len(p) != 1 || p[0].WorkerID != remoteID || !p[0].NextAt.Equal(r.clock.get().Add(2*time.Minute)) {
		t.Fatalf("pending = %+v", p)
	}

	r.svc.retryRemovals(ctx) // not due yet
	if r.un.n() != 1 {
		t.Fatalf("retried before it was due: %d calls", r.un.n())
	}
	r.clock.add(3 * time.Minute)
	r.svc.retryRemovals(ctx) // due, still unreachable: next delay 10 min, no new audit
	if r.un.n() != 2 || len(r.audit.messages(AuditUninstall)) != 1 {
		t.Fatalf("calls=%d audits=%q", r.un.n(), r.audit.messages(AuditUninstall))
	}
	if p := r.pending(t); len(p) != 1 || p[0].Attempts != 2 || !p[0].NextAt.Equal(r.clock.get().Add(10*time.Minute)) {
		t.Fatalf("pending after 2nd attempt = %+v", p)
	}
	r.clock.add(11 * time.Minute)
	mu.Lock()
	reachable = true
	mu.Unlock()
	r.svc.retryRemovals(ctx)
	if p := r.pending(t); len(p) != 0 {
		t.Fatalf("pending after success = %+v", p)
	}
	if msgs := r.audit.messages(AuditUninstall); len(msgs) != 2 || msgs[1] != "Uninstalled syred from box: Removed the systemd user unit for box" {
		t.Fatalf("audits = %q", msgs)
	}

	// Gave up after 30 days.
	mu.Lock()
	reachable = false
	mu.Unlock()
	r.svc.putRemoval(ctx, PendingRemoval{WorkerID: otherID, Name: "old", Launch: store.LaunchSSH, SSHTarget: "me@old", RemovedAt: r.clock.get().Add(-31 * 24 * time.Hour)})
	r.svc.retryRemovals(ctx)
	if p := r.pending(t); len(p) != 0 {
		t.Fatalf("expired removal kept: %+v", p)
	}
	if msgs := r.audit.messages(AuditUninstall); !strings.Contains(msgs[len(msgs)-1], "Gave up uninstalling syred from old after 30 days") {
		t.Fatalf("audits = %q", msgs)
	}
}

// stopping is a hub that is shutting down: it starts no background work.
type stopping struct{}

func (stopping) Go(func(ctx context.Context)) bool { return false }

// An uninstall the hub stops before running stays pending, recorded, and runs when the
// hub next starts.
func TestUninstallAtShutdownStaysPending(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.svc.background = stopping{}
	ctx := context.Background()
	r.svc.Uninstall(ctx, store.Worker{ID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box"}, false, nil)
	if p := r.pending(t); len(p) != 1 || p[0].WorkerID != remoteID {
		t.Fatalf("pending = %+v, want box's uninstall", p)
	}
	if msgs := r.audit.messages(AuditUninstall); len(msgs) != 1 || !strings.Contains(msgs[0], "tries again when it next starts") {
		t.Fatalf("audits = %q", msgs)
	}
	r.svc.retryRemovals(ctx)
	if r.un.n() != 1 || len(r.pending(t)) != 0 {
		t.Fatalf("after the next start: calls=%d pending=%+v", r.un.n(), r.pending(t))
	}
}

// Even a stray attempt checks first that the machine is gone: one in use again is
// never uninstalled, and its pending removal is dropped.
func TestAttemptLeavesMachineInUse(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.st.EnsureWorker(ctx, store.Worker{ID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box"}); err != nil {
		t.Fatal(err)
	}
	r.svc.putRemoval(ctx, PendingRemoval{WorkerID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box", RemovedAt: r.clock.get()})
	r.svc.attemptUninstall(ctx, PendingRemoval{WorkerID: remoteID, Launch: store.LaunchSSH, SSHTarget: "me@box"})
	if r.un.n() != 0 {
		t.Fatalf("uninstalled a machine in use: %d calls", r.un.n())
	}
	if p := r.pending(t); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}
}

// A pending-removal update whose read fails (a cancelled context at shutdown) leaves
// the other pending removals alone instead of saving a list built from nothing.
func TestRemovalUpdateWithFailedReadKeepsOthers(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	r.svc.putRemoval(ctx, PendingRemoval{WorkerID: remoteID, Name: "box", Launch: store.LaunchSSH, SSHTarget: "me@box", RemovedAt: time.Now().UTC()})
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	r.svc.putRemoval(cancelled, PendingRemoval{WorkerID: otherID, Name: "old", Launch: store.LaunchSSH, SSHTarget: "me@old", RemovedAt: time.Now().UTC()})
	if p := r.pending(t); len(p) != 1 || p[0].WorkerID != remoteID {
		t.Fatalf("pending after a failed read = %+v, want box kept", p)
	}
}

func TestSummarizeUninstall(t *testing.T) {
	t.Parallel()
	out := "Disabled syred.service\nRemoved /x/syred.service\nRemoved the systemd user unit for box\nKept the agent hooks: still used by host on this account\n"
	if got := summarizeUninstall(out); got != "Removed the systemd user unit for box; Kept the agent hooks: still used by host on this account" {
		t.Fatalf("summary = %q", got)
	}
	if got := summarizeUninstall("nothing useful"); got != "done" {
		t.Fatalf("summary = %q", got)
	}
}

// A long label is cut on a character boundary.
func TestCleanLabelCutsOnRunes(t *testing.T) {
	t.Parallel()
	if got := cleanLabel(strings.Repeat("a", 63)+"日本", "def"); !utf8.ValidString(got) || got != strings.Repeat("a", 63)+"日" {
		t.Fatalf("cleanLabel = %q", got)
	}
}

func TestJoinHubURL(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.hub.listen = "0.0.0.0:8420"
	req := httptest.NewRequest(http.MethodPost, "/api/machines/join-codes", nil)
	req.Host = "desk.lan:8420"
	if got := r.svc.joinHubURL(req); got != "http://desk.lan:8420" {
		t.Fatalf("browser host: %q", got)
	}
	req.Host = "127.0.0.1:8420"
	if got := r.svc.joinHubURL(req); strings.Contains(got, "127.0.0.1") || !strings.HasSuffix(got, ":8420") {
		t.Fatalf("loopback must become this host's name: %q", got)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Host = "desk.example.ts.net"
	if got := r.svc.joinHubURL(req); got != "https://desk.example.ts.net" {
		t.Fatalf("https proxy: %q", got)
	}
	r.hub.public = "https://syre.example.ts.net/"
	if got := r.svc.joinHubURL(req); got != "https://syre.example.ts.net" {
		t.Fatalf("public url: %q", got)
	}
}
