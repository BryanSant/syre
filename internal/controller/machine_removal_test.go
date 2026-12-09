package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

// testClock is a settable clock (restart_test.go).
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

func uninstallAudits(t *testing.T, st store.Store) []store.AuditEvent {
	t.Helper()
	ev, err := st.ListAudit(context.Background(), store.AuditFilter{Action: machineauth.AuditUninstall})
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(ev) // oldest first
	return ev
}

func auditMessages(ev []store.AuditEvent) string {
	var out []string
	for _, e := range ev {
		out = append(out, e.Message)
	}
	return strings.Join(out, "\n")
}

// Removing the hub's own machine runs `syred uninstall --worker <id>` locally and
// records what it did.
func TestRemoveLocalMachineRunsSyredUninstall(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	if _, err := lt.st.EnsureWorker(context.Background(), store.Worker{ID: localID, Name: "hubhost", Launch: store.LaunchLocal}); err != nil {
		t.Fatal(err)
	}
	if code, _ := lt.do(t, http.MethodDelete, "/api/workers/"+localID); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	waitFor(t, 5*time.Second, "local uninstall", func() bool {
		return slices.Contains(lt.runner.subcommands(), "uninstall")
	})
	lt.runner.mu.Lock()
	var call []string
	for _, c := range lt.runner.calls {
		if c[1] == "uninstall" {
			call = c
		}
	}
	lt.runner.mu.Unlock()
	if !slices.Equal(call, []string{"/opt/syre/bin/syred", "uninstall", "--worker", localID}) {
		t.Fatalf("uninstall call = %q", call)
	}
	waitFor(t, 5*time.Second, "audit", func() bool {
		ev := uninstallAudits(t, lt.st)
		return len(ev) == 1 && strings.HasPrefix(ev[0].Message, "Uninstalled syred from hubhost")
	})
}

// A removed ssh machine the hub could not reach stays pending; adding it again drops
// the pending removal, so it is never uninstalled.
func TestReaddedMachineIsNotUninstalled(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	lt.srv.launch.uninstallRemote = func(_ context.Context, target, _, _ string) (string, error) {
		return "", fmt.Errorf("ssh %s: %w: connect timed out", target, sshutil.ErrUnreachable)
	}
	lt.addSSHWorker(t, remoteID, "box", "me@box")
	if code, _ := lt.do(t, http.MethodDelete, "/api/workers/"+remoteID); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	waitFor(t, 5*time.Second, "pending removal", func() bool { return len(mustRemovals(t, lt.srv)) == 1 })
	if _, err := lt.srv.recordSSHWorker(context.Background(), sshutil.BootstrapResult{WorkerID: remoteID, Name: "box", Target: "me@box"}); err != nil {
		t.Fatal(err)
	}
	if p := mustRemovals(t, lt.srv); len(p) != 0 {
		t.Fatalf("re-adding kept the pending removal: %+v", p)
	}
}

// A manual machine removed while offline is told to uninstall itself (4001) when it
// reconnects with its old credential, exactly once; a wrong secret gets nothing.
func TestRemoveOfflineManualMachineUninstallsOnReconnect(t *testing.T) {
	t.Parallel()
	srv, ts, _ := newMachineAuthServer(t)
	credA := testMachineCredential(t, srv, wA)
	a, _ := dialWorker(t, ts, credA, wA)
	waitFor(t, 3*time.Second, "A online", func() bool { return srv.hub.IsWorkerConnected(wA) })
	_ = a.conn.Close(websocket.StatusNormalClosure, "")
	waitFor(t, 3*time.Second, "A offline", func() bool { return !srv.hub.IsWorkerConnected(wA) })

	if code, body := apiCall(t, ts, http.MethodDelete, "/api/workers/"+wA, "", machineAdminTok); code != 200 {
		t.Fatalf("delete: %d %v", code, body)
	}
	pending := mustRemovals(t, srv)
	_, secretA, _ := auth.ParseMachineCredential(credA)
	if len(pending) != 1 || len(pending[0].Creds) != 1 || secretA == "" || strings.Contains(pending[0].Creds[0].Hash, secretA) {
		t.Fatalf("pending = %+v", pending)
	}
	if ev := uninstallAudits(t, srv.store); len(ev) != 1 || !strings.Contains(ev[0].Message, "it uninstalls itself when it next connects") {
		t.Fatalf("audits = %q", auditMessages(ev))
	}

	id, _, _ := auth.ParseMachineCredential(credA)
	if _, code := dialWorker(t, ts, auth.FormatMachineCredential(id, strings.Repeat("y", 43)), wA); code != http.StatusUnauthorized {
		t.Fatalf("wrong secret for a removed credential: %d", code)
	}

	back, code := dialWorker(t, ts, credA, wA)
	if code != 0 {
		t.Fatalf("removed machine's reconnect refused at upgrade: %d", code)
	}
	if st := back.waitClosed(t); st != websocket.StatusCode(protocol.WSCloseWorkerRemoved) {
		t.Fatalf("close = %d, want 4001", st)
	}
	if srv.hub.IsWorkerConnected(wA) {
		t.Fatal("a removed machine registered again")
	}
	if _, err := srv.store.GetWorker(context.Background(), wA); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removed machine recorded again: %v", err)
	}
	if p := mustRemovals(t, srv); len(p) != 0 {
		t.Fatalf("pending after reconnect = %+v", p)
	}
	if ev := uninstallAudits(t, srv.store); len(ev) != 2 || !strings.Contains(ev[1].Message, "told to uninstall itself") {
		t.Fatalf("audits = %q", auditMessages(ev))
	}
	if _, code := dialWorker(t, ts, credA, wA); code != http.StatusUnauthorized {
		t.Fatalf("second reconnect: %d, want 401", code)
	}
}

// A connected manual machine gets 4001 and removes itself; nothing stays pending.
func TestRemoveConnectedManualMachine(t *testing.T) {
	t.Parallel()
	srv, ts, _ := newMachineAuthServer(t)
	credA := testMachineCredential(t, srv, wA)
	a, _ := dialWorker(t, ts, credA, wA)
	waitFor(t, 3*time.Second, "A online", func() bool { return srv.hub.IsWorkerConnected(wA) })
	if code, _ := apiCall(t, ts, http.MethodDelete, "/api/workers/"+wA, "", machineAdminTok); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if st := a.waitClosed(t); st != websocket.StatusCode(protocol.WSCloseWorkerRemoved) {
		t.Fatalf("close = %d, want 4001", st)
	}
	if p := mustRemovals(t, srv); len(p) != 0 {
		t.Fatalf("pending = %+v", p)
	}
	if ev := uninstallAudits(t, srv.store); len(ev) != 1 || !strings.Contains(ev[0].Message, "uninstalls itself") {
		t.Fatalf("audits = %q", auditMessages(ev))
	}
}

// Removing a machine drops its admission pacing entries; other machines keep theirs.
func TestRemoveMachineForgetsAdmission(t *testing.T) {
	t.Parallel()
	lt := newLaunchTest(t)
	ctx := context.Background()
	for _, w := range []store.Worker{{ID: remoteID, Name: "box"}, {ID: otherID, Name: "other"}} {
		if _, err := lt.st.EnsureWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	h := lt.srv.hub
	now := time.Now()
	for _, id := range []string{remoteID, otherID} {
		h.admission.recordLaunch(id, 512, now)
	}

	if code, _ := lt.do(t, http.MethodDelete, "/api/workers/"+remoteID); code != 200 {
		t.Fatalf("delete: %d", code)
	}

	h.admission.mu.Lock()
	_, last := h.admission.lastLaunchAt[remoteID]
	_, prov := h.admission.provisional[remoteID]
	_, otherLast := h.admission.lastLaunchAt[otherID]
	h.admission.mu.Unlock()
	if last || prov {
		t.Fatalf("admission entries kept for the removed machine: lastLaunch=%v provisional=%v", last, prov)
	}
	if !otherLast {
		t.Fatal("admission entry of another machine was dropped")
	}
}

func mustRemovals(t *testing.T, srv *Server) []machineauth.PendingRemoval {
	t.Helper()
	list, err := srv.machineAuth.Pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return list
}
