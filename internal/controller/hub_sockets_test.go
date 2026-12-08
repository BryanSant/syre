package controller

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func (th *testHub) socketCount() int {
	th.h.mu.RLock()
	defer th.h.mu.RUnlock()
	return len(th.h.sockets)
}

// TestHubShutdownClosesEverySocket: Shutdown closes every worker and browser WebSocket
// with a close frame (StatusGoingAway, so syred reconnects at once) whatever state its
// handler is in: registered, still waiting for worker.hello, or a peer that does not
// answer (bounded by socketCloseGrace). A socket arriving during or after shutdown is
// turned away the same way.
func TestHubShutdownClosesEverySocket(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	worker := th.connectWorker(t, testWorkerInfo("w-live", "live"), nil, "w-live")
	browser := th.dialBrowser(t)
	helloless := th.dialPeer(t, "/ws/worker", false)
	stuck := th.dialWorkerOpts(t, testWorkerInfo("w-stuck", "stuck"), nil, true)
	waitFor(t, 5*time.Second, "the stuck worker to register", func() bool { return th.h.IsWorkerConnected("w-stuck") })
	waitFor(t, 5*time.Second, "four tracked sockets", func() bool { return th.socketCount() == 4 })

	start := time.Now()
	shutdown := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		shutdown <- th.h.Shutdown(ctx)
	}()
	for name, peer := range map[string]*fakeWorker{"registered worker": worker, "browser": browser, "worker before hello": helloless} {
		if code := peer.waitClosed(time.Second); code != websocket.StatusGoingAway {
			t.Errorf("%s: close status %v, want %v", name, code, websocket.StatusGoingAway)
		}
	}
	if err := <-shutdown; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if took := time.Since(start); took > socketCloseGrace+2*time.Second {
		t.Fatalf("Shutdown took %v with a peer that does not answer", took)
	}
	// The stuck peer's connection is closed too: once it reads, it finds the close frame
	// and the end of the stream.
	stuck.resumeReading()
	if code := stuck.waitClosed(time.Second); code != websocket.StatusGoingAway {
		t.Errorf("unanswering worker: close status %v, want %v", code, websocket.StatusGoingAway)
	}
	if n := th.socketCount(); n != 0 {
		t.Errorf("%d sockets still tracked after Shutdown", n)
	}

	late := th.dialPeer(t, "/ws/worker", false)
	if code := late.waitClosed(time.Second); code != websocket.StatusGoingAway {
		t.Errorf("socket accepted after Shutdown: close status %v, want %v", code, websocket.StatusGoingAway)
	}
}
