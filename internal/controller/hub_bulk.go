package controller

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/protocol"
)

const (
	// bulkReadLimit bounds a single binary chunk frame on the bulk WebSocket (max chunk
	// is 256 KiB plus framing header).
	bulkReadLimit = 2 << 20
	// bulkSendQueue bounds queued outgoing bulk frames per bulk connection.
	bulkSendQueue = 64
	// bulkWriteTimeout bounds a single WebSocket write of one bulk chunk frame.
	bulkWriteTimeout = 30 * time.Second
	// bulkDialTimeout bounds waiting for an on-demand bulk WebSocket to connect.
	bulkDialTimeout = 15 * time.Second
	// defaultBulkIdle closes an idle bulk WebSocket so idle machines keep zero extra
	// sockets or ssh processes open.
	defaultBulkIdle = 60 * time.Second
)

// bulkChannel holds the on-demand uncompressed bulk WebSocket attached to one control
// workerConn. Its token binds bulk upgrades strictly to this live link.
type bulkChannel struct {
	token string

	mu      sync.Mutex
	conn    *bulkConn
	dialing bool
	dialErr error
	waiters []chan struct{}
	closed  bool
}

type bulkConn struct {
	ws         *websocket.Conn
	raw        io.Closer
	sendCh     chan []byte
	done       chan struct{}
	cancel     context.CancelFunc
	lastActive atomic.Int64

	// mu guards closing, set once the idle reaper decided to close the socket.
	mu      sync.Mutex
	closing bool
}

func newBulkToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func newBulkChannel() *bulkChannel {
	return &bulkChannel{token: newBulkToken()}
}

func (bc *bulkConn) touch() {
	bc.lastActive.Store(time.Now().UnixNano())
}

// offer queues frame without waiting. It refuses once the socket is closing for
// idleness (closing), so a frame is never queued on a socket nothing will write it to;
// it reports a full queue as neither.
func (bc *bulkConn) offer(frame []byte) (queued, closing bool) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.closing {
		return false, true
	}
	bc.touch()
	select {
	case bc.sendCh <- frame:
		return true, false
	default:
		return false, false
	}
}

// idleOut marks the socket closing when it carried nothing for idle and has nothing
// queued, and reports whether it is closing. It excludes offer, so the decision and a
// frame queued at the same moment cannot cross.
func (bc *bulkConn) idleOut(idle time.Duration) bool {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if time.Since(time.Unix(0, bc.lastActive.Load())) >= idle && len(bc.sendCh) == 0 {
		bc.closing = true
	}
	return bc.closing
}

func (c *bulkChannel) current() *bulkConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.touch()
	}
	return c.conn
}

func (c *bulkChannel) closeAll() {
	c.mu.Lock()
	c.closed = true
	prev := c.conn
	c.conn = nil
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	if prev != nil {
		prev.cancel()
	}
}

func (c *bulkChannel) attach(bc *bulkConn) (ok bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	prev := c.conn
	c.conn = bc
	c.dialing = false
	c.dialErr = nil
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	if prev != nil {
		prev.cancel()
	}
	return true
}

func (c *bulkChannel) detach(bc *bulkConn) {
	c.mu.Lock()
	if c.conn == bc {
		c.conn = nil
	}
	c.mu.Unlock()
}

func (c *bulkChannel) failDial(err error) {
	c.mu.Lock()
	c.dialing = false
	c.dialErr = err
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
}

// registerBulkToken indexes wc by its per-link bulk token until unregisterBulkToken.
func (h *Hub) registerBulkToken(wc *workerConn) {
	h.mu.Lock()
	h.bulkTokens[wc.bulk.token] = wc
	h.mu.Unlock()
}

func (h *Hub) unregisterBulkToken(wc *workerConn) {
	h.mu.Lock()
	if h.bulkTokens[wc.bulk.token] == wc {
		delete(h.bulkTokens, wc.bulk.token)
	}
	h.mu.Unlock()
	wc.bulk.closeAll()
}

// lookupBulkWorker returns the live workerConn bound to token (verified against workerID
// when non-empty).
func (h *Hub) lookupBulkWorker(workerID, token string) *workerConn {
	if token == "" {
		return nil
	}
	h.mu.RLock()
	wc := h.bulkTokens[token]
	h.mu.RUnlock()
	if wc == nil {
		return nil
	}
	if workerID != "" && wc.id != workerID {
		return nil
	}
	return wc
}

func (h *Hub) bulkIdle() time.Duration {
	if h.BulkIdleTimeout > 0 {
		return h.BulkIdleTimeout
	}
	return defaultBulkIdle
}

// HandleWorkerBulkUpgrade validates a worker's bulk WebSocket upgrade request, accepts it
// with CompressionDisabled, and serves binary bulk frames until the bulk socket closes.
// Used by both Server.handleWorkerBulkWS and test harnesses.
func (h *Hub) HandleWorkerBulkUpgrade(w http.ResponseWriter, r *http.Request, bound machineauth.Bound, hasBound bool) {
	workerID := strings.TrimSpace(r.Header.Get(protocol.WorkerIDHeader))
	token := strings.TrimSpace(r.Header.Get(protocol.LinkTokenHeader))
	if hasBound && bound.WorkerID != "" && workerID != "" && bound.WorkerID != workerID {
		http.Error(w, "worker id does not match credential", http.StatusForbidden)
		return
	}
	if workerID == "" && hasBound {
		workerID = bound.WorkerID
	}
	wc := h.lookupBulkWorker(workerID, token)
	if wc == nil {
		http.Error(w, "unknown or expired bulk link token", http.StatusUnauthorized)
		return
	}
	conn, raw, err := acceptWebSocket(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		h.logger.Warn("accept worker bulk ws failed", "worker_id", wc.id, "err", err)
		return
	}
	h.ServeWorkerBulkConn(r.Context(), wc, conn, raw)
}

// ServeWorkerBulkConn attaches an uncompressed bulk WebSocket to wc and pumps binary
// frames in both directions until the bulk socket closes, goes idle, or wc's control link
// ends. Ending a bulk connection never tears down the control link.
func (h *Hub) ServeWorkerBulkConn(ctx context.Context, wc *workerConn, conn *websocket.Conn, raw io.Closer) {
	release, ok := h.trackSocket(conn, raw)
	if !ok {
		return
	}
	defer release()
	conn.SetReadLimit(bulkReadLimit)

	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLink := context.AfterFunc(wc.ctx, cancel)
	defer stopLink()
	stopHub := context.AfterFunc(h.ctx, cancel)
	defer stopHub()

	bc := &bulkConn{
		ws:     conn,
		raw:    raw,
		sendCh: make(chan []byte, bulkSendQueue),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	bc.touch()
	if !wc.bulk.attach(bc) {
		_ = conn.Close(websocket.StatusGoingAway, "control link closed")
		return
	}
	defer func() {
		wc.bulk.detach(bc)
		close(bc.done)
		_ = conn.Close(websocket.StatusNormalClosure, "bulk closed")
	}()

	var wg sync.WaitGroup
	// Writer goroutine
	wg.Go(func() {
		for {
			select {
			case <-bctx.Done():
				return
			case frame := <-bc.sendCh:
				wctx, wcancel := context.WithTimeout(bctx, bulkWriteTimeout)
				err := conn.Write(wctx, websocket.MessageBinary, frame)
				wcancel()
				if err != nil {
					cancel()
					return
				}
				bc.touch()
			}
		}
	})

	// Idle reaper
	idle := h.bulkIdle()
	wg.Go(func() {
		tick := time.NewTicker(max(idle/4, 50*time.Millisecond))
		defer tick.Stop()
		for {
			select {
			case <-bctx.Done():
				return
			case <-tick.C:
				if bc.idleOut(idle) {
					cancel()
					return
				}
			}
		}
	})

	// Reader loop: only bulk frames travel on the bulk channel.
	for {
		mt, data, err := conn.Read(bctx)
		if err != nil {
			cancel()
			break
		}
		bc.touch()
		if mt != websocket.MessageBinary || !protocol.IsBulkFrame(data) {
			continue
		}
		if protocol.IsTransferChunk(data) {
			h.transfer.OnChunk(bctx, linkOf(wc), data)
			continue
		}
		h.dispatch.frame(bctx, wc, data)
	}
	wg.Wait()
}

// ensureBulk returns wc's active uncompressed bulk WebSocket, opening one on demand when
// idle. Outbound workers dial the hub upon MsgBulkDial; ssh/local workers are dialed by
// the hub's attacher.
func (h *Hub) ensureBulk(ctx context.Context, wc *workerConn) (*bulkConn, error) {
	if bc := wc.bulk.current(); bc != nil {
		return bc, nil
	}
	c := wc.bulk
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fleet.ErrNoLink
	}
	if c.conn != nil {
		bc := c.conn
		bc.touch()
		c.mu.Unlock()
		return bc, nil
	}
	ch := make(chan struct{})
	c.waiters = append(c.waiters, ch)
	needDial := !c.dialing
	if needDial {
		c.dialing = true
		c.dialErr = nil
	}
	c.mu.Unlock()

	if needDial {
		if wc.transport == TransportOutbound {
			if !h.sendWorkerJSON(wc, protocol.MsgBulkDial, struct{}{}) {
				c.failDial(fleet.ErrBusy)
			}
		} else {
			h.startHubBulkDial(wc)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, bulkDialTimeout)
	defer cancel()
	select {
	case <-ch:
		c.mu.Lock()
		bc, err, closed := c.conn, c.dialErr, c.closed
		c.mu.Unlock()
		if bc != nil {
			bc.touch()
			return bc, nil
		}
		if closed {
			return nil, fleet.ErrNoLink
		}
		if err != nil {
			return nil, err
		}
		return nil, fleet.ErrNoLink
	case <-wc.ctx.Done():
		return nil, fleet.ErrNoLink
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		c.failDial(errors.New("timed out waiting for bulk channel"))
		return nil, errors.New("timed out waiting for bulk channel")
	}
}

func (h *Hub) startHubBulkDial(wc *workerConn) {
	if h.bulkDial == nil {
		wc.bulk.failDial(errors.New("hub bulk dialer is not configured"))
		return
	}
	started := h.goBackground(func(hubCtx context.Context) {
		// connCtx lives as long as the socket does, not as long as its dial: an ssh or
		// guest connection is a child process that is killed when the context it was
		// started with ends.
		connCtx, cancel := context.WithCancel(wc.ctx)
		defer cancel()
		ws, raw, err := h.bulkDial(connCtx, wc.id, wc.bulk.token)
		if err != nil {
			wc.bulk.failDial(fmt.Errorf("dial bulk channel: %w", err))
			return
		}
		defer raw.Close()
		h.ServeWorkerBulkConn(hubCtx, wc, ws, raw)
	})
	if !started {
		wc.bulk.failDial(fleet.ErrNoLink)
	}
}

// sendWorkerBulkFrame queues a binary bulk frame on wc's uncompressed bulk WebSocket,
// opening it on demand if idle, and waits for room in its queue. A socket that is closing
// (for idleness, or because it failed) takes no frame: the send waits for it to be gone
// and goes once more, on a new socket.
func (h *Hub) sendWorkerBulkFrame(ctx context.Context, wc *workerConn, frame []byte) error {
	for attempt := range 2 {
		bc, err := h.ensureBulk(ctx, wc)
		if err != nil {
			return err
		}
		queued, closing := bc.offer(frame)
		if queued {
			return nil
		}
		if !closing {
			select {
			case bc.sendCh <- frame:
				bc.touch()
				return nil
			case <-bc.done:
			case <-wc.ctx.Done():
				return fleet.ErrNoLink
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-bc.done:
		case <-wc.ctx.Done():
			return fleet.ErrNoLink
		case <-ctx.Done():
			return ctx.Err()
		}
		if attempt > 0 || wc.ctx.Err() != nil {
			break
		}
	}
	return errors.New("bulk channel closed")
}
