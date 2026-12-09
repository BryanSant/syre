package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

// TestHubDetectsSilentWorker: a daemon that stops answering (it neither sends nor reads,
// so pings go unanswered) is dropped after LinkDead and marked offline at once.
func TestHubDetectsSilentWorker(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.LinkQuiet = 50 * time.Millisecond
	th.h.LinkDead = 300 * time.Millisecond
	th.h.StaleWorkerTimeout = time.Hour
	const id = "silent-worker"
	th.dialWorkerOpts(t, testWorkerInfo(id, "silent"), nil, true)
	waitFor(t, 5*time.Second, "worker to register", func() bool { return th.h.IsWorkerConnected(id) })
	start := time.Now()
	waitFor(t, 5*time.Second, "worker marked offline", func() bool {
		w, err := th.st.GetWorker(context.Background(), id)
		return err == nil && w.Status == store.WorkerOffline
	})
	if got := time.Since(start); got < 250*time.Millisecond {
		t.Fatalf("offline after %v, before the link could be dead", got)
	}
	if th.h.IsWorkerConnected(id) {
		t.Fatal("dead link still registered")
	}
}

// TestHubKeepsQuietButLiveWorker: a daemon that sends nothing but answers pings stays
// connected and online.
func TestHubKeepsQuietButLiveWorker(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	// The hub reads pongs in its read loop, after whatever frame it is handling: LinkDead
	// leaves room for a slow SQLite call on a loaded machine, and LinkQuiet still pings
	// many times within it.
	th.h.LinkQuiet = 50 * time.Millisecond
	th.h.LinkDead = time.Second
	const id = "quiet-worker"
	th.connectWorker(t, testWorkerInfo(id, "quiet"), nil, id)
	// Real pings over a real socket: the link has to outlive LinkDead in wall time.
	time.Sleep(2 * th.h.LinkDead)
	if !th.h.IsWorkerConnected(id) {
		t.Fatal("a live link was dropped")
	}
	if w, err := th.st.GetWorker(context.Background(), id); err != nil || w.Status != store.WorkerOnline {
		t.Fatalf("status %q, err %v", w.Status, err)
	}
}

// TestHubWorkerPortsOnDemand: the hub asks the daemon for its ports and caches the
// answer; with the daemon gone it serves the cached list.
func TestHubWorkerPortsOnDemand(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	const id = "ports-worker"
	fw := th.connectWorker(t, testWorkerInfo(id, "ports"), nil, id)
	type result struct {
		p     protocol.WorkerPortsPayload
		fresh bool
		err   error
	}
	got := make(chan result, 1)
	go func() {
		p, fresh, err := th.h.observed.Ports(context.Background(), id)
		got <- result{p, fresh, err}
	}()
	req := fw.expect(protocol.MsgWorkerPortsRequest, 5*time.Second)
	raw, err := protocol.NewEnvelope(protocol.MsgWorkerPorts, req.ID, protocol.WorkerPortsPayload{
		Ports: []protocol.ListeningPort{{Port: 5173, Process: "node"}}, CollectedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fw.conn.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil || !r.fresh || len(r.p.Ports) != 1 || r.p.Ports[0].Port != 5173 {
		t.Fatalf("ports %+v fresh %v err %v", r.p, r.fresh, r.err)
	}
	// An unsolicited update replaces the cache; with the daemon gone, the cache answers.
	fw.send(protocol.MsgWorkerPorts, protocol.WorkerPortsPayload{Ports: []protocol.ListeningPort{{Port: 8080}}})
	waitFor(t, 3*time.Second, "cached ports", func() bool {
		p, ok := th.h.observed.CachedPorts(id)
		return ok && len(p.Ports) == 1 && p.Ports[0].Port == 8080
	})
	fw.close()
	waitFor(t, 3*time.Second, "worker to disconnect", func() bool { return !th.h.IsWorkerConnected(id) })
	p, fresh, err := th.h.observed.Ports(context.Background(), id)
	if err != nil || fresh || len(p.Ports) != 1 || p.Ports[0].Port != 8080 {
		t.Fatalf("cached ports %+v fresh %v err %v", p, fresh, err)
	}
}
