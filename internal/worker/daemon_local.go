package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/linkwatch"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/coder/websocket"
)

// runLocal serves the hub on the local socket (no controller URL configured): the hub
// attaches, directly or through `syred attach` over SSH, and gets exactly the
// session an outbound connection would. Sessions belong to the daemon, so a dropped
// link or a restarted hub only ends the connection; the next attach sends worker.hello
// with the live tasks and the hub resyncs. A newer attach replaces an older one (a
// half-open SSH link the hub already gave up on). Removal by the hub (close 4001)
// uninstalls this identity (service, that hub's authorized_keys grant, hooks if it was
// the account's last syred) and stops the daemon.
func (d *Daemon) runLocal(ctx context.Context) error {
	path := d.SocketPath
	if path == "" {
		path = LocalSocketPath(d.stateDir(), d.cfg.WorkerID)
	}
	ln, err := listenLocal(path)
	if err != nil {
		d.shutdown()
		return err
	}
	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	removed := make(chan string, 1)
	var removedOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.AttachPath, func(w http.ResponseWriter, r *http.Request) {
		hubID := strings.TrimSpace(r.Header.Get(protocol.HubIDHeader))
		if activeHub := d.attachedOtherHub(hubID); activeHub != "" {
			d.logger.Warn("rejecting attach from another hub; syred is already in use",
				"active_hub", activeHub, "rejected_hub", hubID)
			http.Error(w, formatAttachInUseError(activeHub), http.StatusConflict)
			return
		}
		lv := linkwatch.New(d.linkConfig(), nil)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			OnPingReceived: func(context.Context, []byte) bool { lv.Received(); return true },
			OnPongReceived: func(context.Context, []byte) { lv.Received() },
			// The hub asks for deflate on ssh, not on the local socket (protocol.LinkCompresses).
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			d.logger.Warn("attach: websocket upgrade failed", "err", err)
			return
		}
		peer := linkPeer{transport: attachTransport(r.Header.Get(protocol.TransportHeader)), addr: "local socket", hubID: hubID}
		if d.serveAttached(ctx, srvCtx, conn, peer, lv) {
			removedOnce.Do(func() { removed <- hubID })
		}
	})
	mux.HandleFunc("GET "+protocol.BulkAttachPath, func(w http.ResponseWriter, r *http.Request) {
		hubID := strings.TrimSpace(r.Header.Get(protocol.HubIDHeader))
		if activeHub := d.attachedOtherHub(hubID); activeHub != "" {
			http.Error(w, formatAttachInUseError(activeHub), http.StatusConflict)
			return
		}
		hc := d.sessionForBulkToken(strings.TrimSpace(r.Header.Get(protocol.LinkTokenHeader)))
		if hc == nil {
			http.Error(w, "unknown or expired bulk link token", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			d.logger.Warn("bulk attach: websocket upgrade failed", "err", err)
			return
		}
		d.serveBulkConn(hc, conn)
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	d.logger.Info("listening on " + path)
	d.link.waiting("")

	var runErr error
	removedBy, wasRemoved := "", false
	select {
	case <-ctx.Done():
		runErr = ctx.Err()
	case removedBy = <-removed:
		wasRemoved = true
		d.logger.Info("removed from the hub; uninstalling and stopping")
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}
	cancel()
	_ = srv.Close() // shutting down: its listener goes with the process
	d.shutdown()
	if wasRemoved {
		d.removedByHub(ctx, removedBy)
	}
	return runErr
}

// attachedOtherHub returns the active hub's id when a different hub is already attached
// (empty when idle, when the same hub is reconnecting, or when either id is absent).
func (d *Daemon) attachedOtherHub(incomingHubID string) string {
	if incomingHubID == "" {
		return ""
	}
	d.attachMu.Lock()
	defer d.attachMu.Unlock()
	if d.attachCancel != nil && d.attachHubID != "" && d.attachHubID != incomingHubID {
		return d.attachHubID
	}
	return ""
}

func formatAttachInUseError(activeHub string) string {
	return fmt.Sprintf("%s (%s); stop syred on this machine (`syred stop`) or remove it from that hub first",
		protocol.AttachInUseMarker, activeHub)
}

// serveAttached serves one attached connection, replacing an existing connection from the
// same hub and rejecting a different hub while the daemon is in use. It reports whether
// the hub removed this machine.
func (d *Daemon) serveAttached(daemonCtx, srvCtx context.Context, conn *websocket.Conn, peer linkPeer, lv *linkwatch.Liveness) bool {
	connCtx, cancel := context.WithCancel(srvCtx)
	done := make(chan struct{})
	d.attachMu.Lock()
	if d.attachCancel != nil && d.attachHubID != "" && peer.hubID != "" && d.attachHubID != peer.hubID {
		activeHub := d.attachHubID
		d.attachMu.Unlock()
		cancel()
		d.logger.Warn("rejecting attach from another hub; syred is already in use",
			"active_hub", activeHub, "rejected_hub", peer.hubID)
		_ = conn.Close(websocket.StatusCode(protocol.WSCloseHubConflict), formatAttachInUseError(activeHub)) // dropping the link: a failed close handshake changes nothing
		return false
	}
	prevCancel, prevDone := d.attachCancel, d.attachDone
	d.attachHubID, d.attachCancel, d.attachDone = peer.hubID, cancel, done
	d.attachMu.Unlock()
	if prevCancel != nil {
		// The old connection's reads end at once; its close handshake is bounded. Wait
		// for it, so two connections never share the daemon's send queues.
		prevCancel()
		<-prevDone
	}
	defer func() {
		cancel()
		d.attachMu.Lock()
		if d.attachDone == done {
			d.attachHubID, d.attachCancel, d.attachDone = "", nil, nil
		}
		d.attachMu.Unlock()
		close(done)
	}()

	err := d.serveConn(daemonCtx, connCtx, conn, peer, lv)
	if websocket.CloseStatus(err) == websocket.StatusCode(protocol.WSCloseWorkerRemoved) {
		return true
	}
	if daemonCtx.Err() == nil {
		// Keep a host wake lock through short outages; drop it if the hub stays away.
		d.wake.Disconnected(d.WakeLockGrace)
		msg := "hub detached; waiting for it to attach again"
		if errors.Is(err, errLinkDead) {
			msg = "hub link dead (" + err.Error() + "); waiting for it to attach again"
		}
		d.logger.Info(msg)
		d.logger.Debug("attach ended", "err", err)
		// A newer attach may already have replaced this one.
		d.attachMu.Lock()
		current := d.attachDone == done
		d.attachMu.Unlock()
		if current {
			errText := ""
			if err != nil {
				errText = err.Error()
			}
			d.link.waiting(errText)
		}
	}
	return false
}

// attachTransport names the transport an attaching hub reported (ssh or local).
func attachTransport(h string) string {
	switch h {
	case "ssh", "local":
		return h
	}
	return "local socket"
}
