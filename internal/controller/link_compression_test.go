package controller

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/protocol"
)

// countingConn counts the bytes a client writes to the wire.
type countingConn struct {
	net.Conn
	n *atomic.Int64
}

func (c countingConn) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return c.Conn.Write(p)
}

// helloLike is a worker.hello-sized JSON payload: many similar records, as hello state
// and spool replays are.
func helloLike() []byte {
	var b bytes.Buffer
	b.WriteString(`{"type":"worker.hello","payload":{"tasks":[`)
	for i := range 4000 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"t-%05d","agent":"claude","status":"running","workdir":"/home/user/src/project-%d","summary":"working on the cache layer"}`, i, i%40)
	}
	b.WriteString(`]}}`)
	return b.Bytes()
}

// The worker link deflates on ssh and outbound and not on local (SYR-SFYXV): the
// accepting side (the hub's /ws/worker, syred's attach socket) allows it, the dialing
// side asks per transport. A hello-sized payload round-trips intact and much smaller.
func TestWorkerLinkCompressionPerTransport(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		transport string
		want      bool
	}{{TransportSSH, true}, {TransportOutbound, true}, {TransportLocal, false}, {"", false}} {
		if got := protocol.LinkCompresses(c.transport); got != c.want {
			t.Errorf("LinkCompresses(%q) = %v", c.transport, got)
		}
	}

	echoed := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The accept options the hub and syred use.
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(20 << 20)
		_, msg, err := conn.Read(r.Context())
		if err == nil {
			echoed <- msg
		}
	}))
	defer srv.Close()

	payload := helloLike()
	for _, transport := range []string{TransportSSH, TransportLocal} {
		t.Run(transport, func(t *testing.T) {
			var written atomic.Int64
			hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return countingConn{Conn: c, n: &written}, nil
			}}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{
				HTTPClient:      hc,
				CompressionMode: linkCompression(transport),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			negotiated := strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")
			if negotiated != protocol.LinkCompresses(transport) {
				t.Fatalf("deflate negotiated = %v on %s", negotiated, transport)
			}
			before := written.Load()
			if err := ws.Write(ctx, websocket.MessageText, payload); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-echoed:
				if !bytes.Equal(got, payload) {
					t.Fatal("payload changed on the way")
				}
			case <-ctx.Done():
				t.Fatal("no message")
			}
			sent := written.Load() - before
			if negotiated && sent*4 > int64(len(payload)) {
				t.Fatalf("compressed %d bytes to %d: less than 4x", len(payload), sent)
			}
			if !negotiated && sent < int64(len(payload)) {
				t.Fatalf("uncompressed link sent %d bytes for %d", sent, len(payload))
			}
			t.Logf("%s: %d bytes on the wire for %d", transport, sent, len(payload))
		})
	}
}
