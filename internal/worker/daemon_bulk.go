package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/protocol"
)

const (
	bulkReadLimit    = 2 << 20
	bulkSendQueue    = 64
	bulkWriteTimeout = 30 * time.Second
	bulkDialTimeout  = 15 * time.Second
	defaultBulkIdle  = 60 * time.Second
)

// daemonBulk manages the on-demand uncompressed bulk WebSocket bound to one control
// connSession.
type daemonBulk struct {
	tokenReady chan struct{}

	mu      sync.Mutex
	token   string
	conn    *daemonBulkConn
	dialing bool
	dialErr error
	waiters []chan struct{}
	closed  bool
}

type daemonBulkConn struct {
	ws         *websocket.Conn
	sendCh     chan []byte
	done       chan struct{}
	cancel     context.CancelFunc
	lastActive atomic.Int64

	// mu guards closing, set once the idle reaper decided to close the socket.
	mu      sync.Mutex
	closing bool
}

func newDaemonBulk() *daemonBulk {
	return &daemonBulk{tokenReady: make(chan struct{})}
}

func (bc *daemonBulkConn) touch() {
	bc.lastActive.Store(time.Now().UnixNano())
}

// offer queues frame without waiting. It refuses once the socket is closing for
// idleness (closing), so a frame is never queued on a socket nothing will write it to;
// it reports a full queue as neither.
func (bc *daemonBulkConn) offer(frame []byte) (queued, closing bool) {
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
func (bc *daemonBulkConn) idleOut(idle time.Duration) bool {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if time.Since(time.Unix(0, bc.lastActive.Load())) >= idle && len(bc.sendCh) == 0 {
		bc.closing = true
	}
	return bc.closing
}

func (b *daemonBulk) setToken(token string) {
	if token == "" {
		return
	}
	b.mu.Lock()
	first := b.token == ""
	b.token = token
	b.mu.Unlock()
	if first {
		close(b.tokenReady)
	}
}

func (b *daemonBulk) getToken() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.token
}

func (b *daemonBulk) waitToken(ctx context.Context, connDone <-chan struct{}) (string, error) {
	if tok := b.getToken(); tok != "" {
		return tok, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, bulkDialTimeout)
	defer cancel()
	select {
	case <-b.tokenReady:
		return b.getToken(), nil
	case <-connDone:
		return "", errors.New("hub link closed")
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("hub did not send bulk link token")
	}
}

func (b *daemonBulk) current() *daemonBulkConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn != nil {
		b.conn.touch()
	}
	return b.conn
}

func (b *daemonBulk) attach(bc *daemonBulkConn) bool {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	prev := b.conn
	b.conn = bc
	b.dialing = false
	b.dialErr = nil
	waiters := b.waiters
	b.waiters = nil
	b.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	if prev != nil {
		prev.cancel()
	}
	return true
}

func (b *daemonBulk) detach(bc *daemonBulkConn) {
	b.mu.Lock()
	if b.conn == bc {
		b.conn = nil
	}
	b.mu.Unlock()
}

func (b *daemonBulk) failDial(err error) {
	b.mu.Lock()
	b.dialing = false
	b.dialErr = err
	waiters := b.waiters
	b.waiters = nil
	b.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
}

func (b *daemonBulk) closeAll() {
	b.mu.Lock()
	b.closed = true
	prev := b.conn
	b.conn = nil
	waiters := b.waiters
	b.waiters = nil
	b.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	if prev != nil {
		prev.cancel()
	}
}

func (d *Daemon) bulkIdle() time.Duration {
	if d.BulkIdleTimeout > 0 {
		return d.BulkIdleTimeout
	}
	return defaultBulkIdle
}

// serveBulkConn attaches conn to hc and pumps binary bulk frames until conn closes,
// goes idle, or hc's control connection ends.
func (d *Daemon) serveBulkConn(hc *connSession, conn *websocket.Conn) {
	conn.SetReadLimit(bulkReadLimit)
	bctx, cancel := context.WithCancel(hc.connCtx)
	defer cancel()

	bc := &daemonBulkConn{
		ws:     conn,
		sendCh: make(chan []byte, bulkSendQueue),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	bc.touch()
	if !hc.bulk.attach(bc) {
		_ = conn.Close(websocket.StatusGoingAway, "control link closed")
		return
	}
	defer func() {
		hc.bulk.detach(bc)
		close(bc.done)
		_ = conn.Close(websocket.StatusNormalClosure, "bulk closed")
	}()

	var wg sync.WaitGroup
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

	idle := d.bulkIdle()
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
		d.handleBulkFrame(bctx, data)
	}
	wg.Wait()
}

// ensureBulk returns hc's active uncompressed bulk WebSocket, opening one on demand.
// Outbound daemons dial the hub's BulkWorkerPath directly; attached daemons ask the hub
// to dial BulkAttachPath via MsgBulkDial.
func (d *Daemon) ensureBulk(ctx context.Context, hc *connSession) (*daemonBulkConn, error) {
	if bc := hc.bulk.current(); bc != nil {
		return bc, nil
	}
	token, err := hc.bulk.waitToken(ctx, hc.connCtx.Done())
	if err != nil {
		return nil, err
	}
	b := hc.bulk
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("hub link closed")
	}
	if b.conn != nil {
		bc := b.conn
		bc.touch()
		b.mu.Unlock()
		return bc, nil
	}
	ch := make(chan struct{})
	b.waiters = append(b.waiters, ch)
	needDial := !b.dialing
	if needDial {
		b.dialing = true
		b.dialErr = nil
	}
	b.mu.Unlock()

	if needDial {
		if hc.peer.transport == "outbound" {
			go d.dialOutboundBulk(hc, token)
		} else {
			raw, err := protocol.NewEnvelope(protocol.MsgBulkDial, "", struct{}{})
			if err != nil || !hc.queues.push(outboundMsg{msgType: websocket.MessageText, data: raw}) {
				b.failDial(errors.New("control link unavailable for bulk dial"))
			}
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, bulkDialTimeout)
	defer cancel()
	select {
	case <-ch:
		b.mu.Lock()
		bc, derr, closed := b.conn, b.dialErr, b.closed
		b.mu.Unlock()
		if bc != nil {
			bc.touch()
			return bc, nil
		}
		if closed {
			return nil, errors.New("hub link closed")
		}
		if derr != nil {
			return nil, derr
		}
		return nil, errors.New("hub link closed")
	case <-hc.connCtx.Done():
		return nil, errors.New("hub link closed")
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		b.failDial(errors.New("timed out waiting for bulk channel"))
		return nil, errors.New("timed out waiting for bulk channel")
	}
}

func (d *Daemon) dialOutboundBulk(hc *connSession, token string) {
	headers := http.Header{
		protocol.WorkerIDHeader:  []string{d.cfg.WorkerID},
		protocol.LinkTokenHeader: []string{token},
	}
	if cred := d.credential(); cred != "" {
		headers.Set("Authorization", "Bearer "+cred)
	}
	dialCtx, cancel := context.WithTimeout(hc.connCtx, bulkDialTimeout)
	conn, _, err := websocket.Dial(dialCtx, protocol.BulkURL(d.cfg.ControllerURL), &websocket.DialOptions{
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancel()
	if err != nil {
		hc.bulk.failDial(fmt.Errorf("dial bulk channel: %w", err))
		return
	}
	d.serveBulkConn(hc, conn)
}

// sendBulkFrame queues frame on hc's uncompressed bulk WebSocket, opening it on demand,
// and waits for room in its queue. A socket that is closing (for idleness, or because it
// failed) takes no frame: the send waits for it to be gone and goes once more, on a new
// socket.
func (d *Daemon) sendBulkFrame(ctx context.Context, hc *connSession, frame []byte) error {
	for attempt := range 2 {
		bc, err := d.ensureBulk(ctx, hc)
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
			case <-hc.connCtx.Done():
				return errors.New("hub link closed")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-bc.done:
		case <-hc.connCtx.Done():
			return errors.New("hub link closed")
		case <-ctx.Done():
			return ctx.Err()
		}
		if attempt > 0 || hc.connCtx.Err() != nil {
			break
		}
	}
	return errors.New("bulk channel closed")
}

// currentSession returns the daemon's active control connection session (nil if none).
func (d *Daemon) currentSession() *connSession {
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	return d.session
}

// sessionForBulkToken returns the active control session if token matches its bulk token.
func (d *Daemon) sessionForBulkToken(token string) *connSession {
	if token == "" {
		return nil
	}
	hc := d.currentSession()
	if hc == nil || hc.bulk.getToken() != token {
		return nil
	}
	return hc
}
