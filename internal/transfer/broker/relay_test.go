package broker

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transferkey"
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

// The sender opens its relay with its grant; the hub forwards its chunks to the
// receiver as they are, and the receiver's receipt back to the sender and to the move.
func TestRelayForwardsAnOpenRelay(t *testing.T) {
	t.Parallel()
	r, _ := authorizedPair(t)
	ctx := context.Background()
	_, g, err := r.s.Authorize(ctx, GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	route, end := r.s.arrangeRelay(g.TransferID, xferA, xferB)
	defer end()
	r.links.Answer(func(m fleettest.Sent) (protocol.Envelope, error) {
		if m.Machine != xferB || m.Type != protocol.MsgTransferRelayOpen {
			t.Errorf("unexpected request %+v", m)
		}
		return envelope(t, protocol.MsgTransferRelayOpened, protocol.TransferRelayPayload{TransferID: g.TransferID, OK: true}), nil
	})
	a := fleet.Link{Machine: xferA, Seq: 1}
	r.s.HandleRelay(ctx, a, envelope(t, protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: g.TransferID}))
	opened := r.links.TakeType(protocol.MsgTransferRelayOpened)
	if len(opened) != 1 || opened[0].Machine != xferA || !opened[0].Payload.(protocol.TransferRelayPayload).OK {
		t.Fatalf("opened answers %+v", opened)
	}
	if rec, err := r.st.GetTransferGrant(ctx, g.TransferID); err != nil || rec.UsedAt == nil {
		t.Fatalf("opening the relay did not spend the grant: %+v %v", rec, err)
	}

	frame, _ := protocol.EncodeTransferChunk(g.TransferID, 1, []byte("encoded bytes"))
	r.s.OnChunk(ctx, a, frame)
	if f := r.links.forwardedFrames(); len(f) != 1 || f[0].machine != xferB || !bytes.Equal(f[0].frame, frame) {
		t.Fatalf("forwarded %+v", f)
	}
	if route.bytes != int64(len("encoded bytes")) || route.chunks != 1 {
		t.Fatalf("route counted %d bytes in %d chunks", route.bytes, route.chunks)
	}

	receipt := protocol.TransferReceipt{TransferID: g.TransferID, EncodedBytes: 13, DecodedBytes: 40}
	r.s.HandleRelay(ctx, fleet.Link{Machine: xferB, Seq: 2}, envelope(t, protocol.MsgTransferRelayDone, receipt))
	if done := r.links.TakeType(protocol.MsgTransferRelayDone); len(done) != 1 || done[0].Machine != xferA {
		t.Fatalf("done forwarded %+v", done)
	}
	if got := <-route.done; got.DecodedBytes != 40 {
		t.Fatalf("receipt %+v", got)
	}
	// A closed relay forwards nothing more.
	r.s.OnChunk(ctx, a, frame)
	if f := r.links.forwardedFrames(); len(f) != 1 {
		t.Fatalf("a closed relay forwarded %d frames", len(f))
	}
}

// A relay whose grant is spent already is refused to its sender.
func TestRelayOpenSpendsTheGrantOnce(t *testing.T) {
	t.Parallel()
	r, pubA := authorizedPair(t)
	ctx := context.Background()
	_, g, err := r.s.Authorize(ctx, GrantRequest{From: xferA, To: xferB, Kind: protocol.TransferKindFiles})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Redeem(ctx, g.TransferID, xferA, transferkey.Fingerprint(pubA)); err != nil {
		t.Fatal(err)
	}
	_, end := r.s.arrangeRelay(g.TransferID, xferA, xferB)
	defer end()
	r.s.HandleRelay(ctx, fleet.Link{Machine: xferA}, envelope(t, protocol.MsgTransferRelayOpen, protocol.TransferRelayPayload{TransferID: g.TransferID}))
	opened := r.links.TakeType(protocol.MsgTransferRelayOpened)
	if len(opened) != 1 {
		t.Fatalf("opened answers %+v", opened)
	}
	if p := opened[0].Payload.(protocol.TransferRelayPayload); p.OK || !strings.Contains(p.Error, transferkey.ErrUsed.Error()) {
		t.Fatalf("opened %+v", p)
	}
	if n := r.links.Count(protocol.MsgTransferRelayOpen); n != 0 {
		t.Fatalf("the receiver was asked to open a refused relay %d times", n)
	}
}
