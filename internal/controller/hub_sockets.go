package controller

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Worker and browser WebSockets are hijacked connections: http.Server.Shutdown neither
// tracks nor closes them, and a handler that returns does not close its connection
// either. So the hub tracks every socket from its accept to its handler's return
// (trackSocket), with the connection under it, and Shutdown closes each one itself
// (closeSockets): a syred learns at once that its hub is gone and reconnects, instead of
// waiting out its liveness timeout on a socket nobody serves.
//
// The connection under the socket is what bounds that close. The WebSocket library's
// Close waits up to five seconds for the peer's answering close frame, reading for it
// itself when no other read is in progress, and nothing in its API cuts that wait short:
// only closing the connection under it does.

// socketCloseGrace bounds how long Shutdown waits for peers to answer its close frames
// before it closes the connections of those that did not.
const socketCloseGrace = 2 * time.Second

const shutdownCloseReason = "controller shutting down"

// acceptWebSocket is websocket.Accept that also returns the connection it hijacked (nil
// on error), for trackSocket.
func acceptWebSocket(w http.ResponseWriter, r *http.Request, opts *websocket.AcceptOptions) (*websocket.Conn, net.Conn, error) {
	hw := &hijackRecorder{ResponseWriter: w}
	conn, err := websocket.Accept(hw, r, opts)
	if err != nil {
		return nil, nil, err
	}
	return conn, hw.conn, nil
}

// hijackRecorder remembers the connection the WebSocket handshake hijacks.
type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, brw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	h.conn = c
	return c, brw, err
}

// trackSocket registers conn, a worker or browser WebSocket just accepted, and raw, the
// connection it runs on, until the returned release runs; release closes the socket (if
// the handler has not) and must run when the handler returns. On a hub that is shutting
// down it closes conn with StatusGoingAway (raw after socketCloseGrace at the latest) and
// returns false: the handler must return at once.
func (h *Hub) trackSocket(conn *websocket.Conn, raw io.Closer) (release func(), ok bool) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		<-closeSockets(context.Background(), map[*websocket.Conn]io.Closer{conn: raw})
		return nil, false
	}
	h.sockets[conn] = raw
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.sockets, conn)
		h.mu.Unlock()
		_ = conn.CloseNow() // dropping the link: a failed close handshake changes nothing
	}, true
}

// closeSockets closes every socket concurrently with a StatusGoingAway close frame. A
// socket whose peer has not answered once socketCloseGrace has passed or ctx is done has
// its connection closed, which ends its close at once. closeSockets returns then; the
// returned channel is closed when every close finished.
func closeSockets(ctx context.Context, socks map[*websocket.Conn]io.Closer) <-chan struct{} {
	var wg sync.WaitGroup
	pending := make(map[*websocket.Conn]chan struct{}, len(socks))
	for c := range socks {
		closed := make(chan struct{})
		pending[c] = closed
		wg.Go(func() {
			defer close(closed)
			_ = c.Close(websocket.StatusGoingAway, shutdownCloseReason) // dropping the link: a failed close handshake changes nothing
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	grace := time.NewTimer(socketCloseGrace)
	defer grace.Stop()
	select {
	case <-done:
		return done
	case <-grace.C:
	case <-ctx.Done():
	}
	for c, closed := range pending {
		select {
		case <-closed:
		default:
			if raw := socks[c]; raw != nil {
				_ = raw.Close() // shutting down: the peer reconnects to the next hub either way
			}
		}
	}
	return done
}
