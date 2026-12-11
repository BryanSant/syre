package controller

import (
	"context"
	"fmt"
	"io"

	"github.com/BryanSant/syre/internal/bulkstream"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// hubStreamPeer adapts one workerConn to bulkstream.Peer: JSON control messages ride the
// control WebSocket and FrameStreamData binary frames ride the uncompressed bulk socket.
type hubStreamPeer struct {
	h  *Hub
	wc *workerConn
}

func hubPeerKey(link fleet.Link) string {
	return fmt.Sprintf("%s#%d", link.Machine, link.Seq)
}

func (p hubStreamPeer) Key() string { return hubPeerKey(linkOf(p.wc)) }

func (p hubStreamPeer) SendJSON(ctx context.Context, msgType string, payload any) error {
	return p.h.sendWorkerJSONCtx(ctx, p.wc, msgType, payload)
}

func (p hubStreamPeer) SendBulk(ctx context.Context, frame []byte) error {
	return p.h.sendWorkerBulkFrame(ctx, p.wc, frame)
}

func (p hubStreamPeer) Compresses() bool { return protocol.LinkCompresses(p.wc.transport) }

func (p hubStreamPeer) Done() <-chan struct{} { return p.wc.ctx.Done() }

// initStreams constructs the hub's bulkstream.Endpoint and registers all stream.* control
// messages and FrameStreamData binary frames on h.dispatch.
func (h *Hub) initStreams() {
	h.streams = bulkstream.New()
	for _, msgType := range []string{
		protocol.MsgStreamOpen,
		protocol.MsgStreamReady,
		protocol.MsgStreamAck,
		protocol.MsgStreamDone,
		protocol.MsgStreamAbort,
	} {
		h.dispatch.Handle(msgType, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
			h.streams.HandleMessage(ctx, hubStreamPeer{h: h, wc: wc}, env)
		}))
	}
	h.dispatch.HandleFrame(protocol.FrameStreamData, func(_ context.Context, from fleet.Link, frame []byte) {
		if wc := h.dispatch.conn(from); wc != nil {
			h.streams.HandleFrame(hubStreamPeer{h: h, wc: wc}, frame)
		}
	})
}

// HandleStream registers a handler for daemon-initiated stream.open requests of kind.
func (h *Hub) HandleStream(kind protocol.StreamKind, fn bulkstream.OpenHandler) {
	h.streams.Handle(kind, fn)
}

// PullStream opens a pull stream on workerID (e.g. fs.read) and returns the ready header
// plus a decoded io.ReadCloser for the stream's bytes.
func (h *Hub) PullStream(ctx context.Context, workerID string, open protocol.StreamOpen, maxBytes int64) (protocol.StreamReady, io.ReadCloser, error) {
	wc := h.workerConnFor(workerID)
	if wc == nil {
		return protocol.StreamReady{}, nil, errWorkerNotConnected
	}
	return h.streams.Pull(ctx, hubStreamPeer{h: h, wc: wc}, open, maxBytes)
}

// PushStream opens a push stream on workerID (e.g. file.upload), automatically selecting
// compression via bulkstream.ChooseEncoding when open.Encoding is empty, and streams src.
func (h *Hub) PushStream(ctx context.Context, workerID string, open protocol.StreamOpen, head []byte, src io.Reader) (protocol.StreamDone, error) {
	wc := h.workerConnFor(workerID)
	if wc == nil {
		return protocol.StreamDone{}, errWorkerNotConnected
	}
	peer := hubStreamPeer{h: h, wc: wc}
	if open.Encoding == "" {
		open.Encoding = bulkstream.ChooseEncoding(peer, open.Filename, head, open.Size)
	}
	return h.streams.Push(ctx, peer, open, src)
}
