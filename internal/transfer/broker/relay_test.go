package broker

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// A relay close racing the relay's opening reads the route under its lock (run with
// -race).
func TestRelayCloseReadsOpenUnderLock(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	route, end := r.s.arrangeRelay("x1", "w-1", "w-2")
	defer end()
	env := envelope(t, protocol.MsgTransferRelayClose, protocol.TransferRelayClose{TransferID: "x1"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.s.mu.Lock()
		route.open = true
		r.s.mu.Unlock()
	}()
	r.s.HandleRelay(context.Background(), fleet.Link{Machine: "w-1"}, env)
	<-done
}

// Only the machine a relay was arranged from may open it or feed it chunks.
func TestRelayOnlyForItsSender(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := ids.UUID()
	route, end := r.s.arrangeRelay(id, xferA, "someone")
	defer end()
	r.s.HandleRelay(context.Background(), fleet.Link{Machine: xferB}, envelope(t, protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: id}))
	opened := r.links.TakeType(protocol.MsgTransferRelayOpened)
	if len(opened) != 1 || opened[0].Machine != xferB {
		t.Fatalf("opened answers %+v", opened)
	}
	if p := opened[0].Payload.(protocol.TransferRelayPayload); p.OK || !strings.Contains(p.Error, "no relay") {
		t.Fatalf("opened %+v", p)
	}
	frame, _ := protocol.EncodeTransferChunk(id, 1, []byte("data"))
	r.s.OnChunk(context.Background(), fleet.Link{Machine: xferB}, frame)
	r.s.mu.Lock()
	route.open = true
	r.s.mu.Unlock()
	r.s.OnChunk(context.Background(), fleet.Link{Machine: xferB}, frame)
	if route.bytes != 0 || len(r.links.forwardedFrames()) != 0 {
		t.Fatalf("forwarded %d bytes from another machine", route.bytes)
	}
}
