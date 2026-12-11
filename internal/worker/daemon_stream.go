package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/bulkstream"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

// daemonStreamPeer adapts one hublink.Link to bulkstream.Peer.
type daemonStreamPeer struct {
	key  string
	link hublink.Link
}

func (p daemonStreamPeer) Key() string { return p.key }

func (p daemonStreamPeer) SendJSON(_ context.Context, msgType string, payload any) error {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return err
	}
	if !p.link.Push(websocket.MessageText, raw) {
		return errors.New("hub link closed")
	}
	return nil
}

func (p daemonStreamPeer) SendBulk(ctx context.Context, frame []byte) error {
	return p.link.PushBulk(ctx, frame)
}

func (p daemonStreamPeer) Compresses() bool { return p.link.Compresses() }

func (p daemonStreamPeer) Done() <-chan struct{} { return p.link.Done() }

// attachStreamHandlers initializes the daemon's unified binary stream endpoint and
// registers its handlers (fs.read, file.upload) on d.handlers.
func (d *Daemon) attachStreamHandlers() {
	d.streams = bulkstream.New()
	d.streams.Handle(protocol.StreamKindFSRead, d.handleFSReadStream)
	d.streams.Handle(protocol.StreamKindFileUpload, d.handleFileUploadStream)

	var linkSeq uint64
	d.handlers.OnLink(func(l hublink.Link) {
		d.streamLinkMu.Lock()
		linkSeq++
		p := daemonStreamPeer{key: fmt.Sprintf("hub#%d", linkSeq), link: l}
		d.streamPeer = p
		d.streamLinkMu.Unlock()
		go func() {
			<-l.Done()
			d.streams.PeerClosed(p.key)
		}()
	})

	for _, msgType := range []string{
		protocol.MsgStreamOpen,
		protocol.MsgStreamReady,
		protocol.MsgStreamAck,
		protocol.MsgStreamDone,
		protocol.MsgStreamAbort,
	} {
		d.handlers.Handle(msgType, func(ctx context.Context, env protocol.Envelope) {
			if p, ok := d.currentStreamPeer(); ok {
				d.streams.HandleMessage(ctx, p, env)
			}
		})
	}
	d.handlers.HandleFrame(protocol.FrameStreamData, func(_ context.Context, frame []byte) {
		if p, ok := d.currentStreamPeer(); ok {
			d.streams.HandleFrame(p, frame)
		}
	})
}

func (d *Daemon) currentStreamPeer() (daemonStreamPeer, bool) {
	d.streamLinkMu.Lock()
	defer d.streamLinkMu.Unlock()
	if d.streamPeer.link == nil {
		return daemonStreamPeer{}, false
	}
	return d.streamPeer, true
}

// pullStream opens a pull stream from the hub (e.g. worker.update).
func (d *Daemon) pullStream(ctx context.Context, open protocol.StreamOpen, maxBytes int64) (protocol.StreamReady, io.ReadCloser, error) {
	p, ok := d.currentStreamPeer()
	if !ok {
		return protocol.StreamReady{}, nil, errors.New("not connected to the hub")
	}
	return d.streams.Pull(ctx, p, open, maxBytes)
}

// handleFSReadStream serves original file bytes over the uncompressed bulk channel,
// validating path confinement, version, and optional byte range, and selecting zstd only
// for compressible files on WAN/SSH links.
func (d *Daemon) handleFSReadStream(ctx context.Context, peer bulkstream.Peer, open protocol.StreamOpen) {
	fh, resolved, st, refused := openViewable(open.Path, d.cfg.AllowedRoots)
	if refused != nil {
		bulkstream.RefuseOpen(ctx, peer, open.ID, refused.code, refused.msg)
		return
	}
	defer fh.Close()

	version := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
	if open.Version != "" && open.Version != version {
		bulkstream.RefuseOpen(ctx, peer, open.ID, protocol.FSReadInvalid, "file changed")
		return
	}
	if open.Offset < 0 || open.Offset > st.Size() || open.Length < 0 {
		bulkstream.RefuseOpen(ctx, peer, open.ID, protocol.FSReadInvalid, "invalid byte range")
		return
	}
	want := st.Size() - open.Offset
	if open.Length > 0 && open.Length < want {
		want = open.Length
	}
	if open.Offset > 0 {
		if _, err := fh.Seek(open.Offset, io.SeekStart); err != nil {
			bulkstream.RefuseOpen(ctx, peer, open.ID, protocol.FSReadInvalid, err.Error())
			return
		}
	}

	var head []byte
	if want > 0 {
		sampleLen := min(int64(encoding.SampleSize), want)
		buf := make([]byte, sampleLen)
		n, err := io.ReadFull(fh, buf)
		if err != nil {
			bulkstream.RefuseOpen(ctx, peer, open.ID, protocol.FSReadInvalid, "file changed during transfer")
			return
		}
		head = buf[:n]
	}
	enc := bulkstream.ChooseEncoding(peer, resolved, head, want)
	var src io.Reader = bytes.NewReader(head)
	if rem := want - int64(len(head)); rem > 0 {
		src = io.MultiReader(bytes.NewReader(head), &exactLenReader{r: fh, left: rem})
	}
	if err := d.streams.ServePull(ctx, peer, open.ID, protocol.StreamReady{
		Encoding: enc,
		Size:     want,
		Version:  version,
	}, src); err != nil && !errors.Is(err, context.Canceled) {
		d.logger.Warn("stream failed", "kind", open.Kind, "path", resolved, "err", err)
	}
}

// exactLenReader reads exactly left bytes from r, returning an error if r ends early
// (e.g. a file truncated while streaming).
type exactLenReader struct {
	r    io.Reader
	left int64
}

func (e *exactLenReader) Read(p []byte) (int, error) {
	if e.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > e.left {
		p = p[:e.left]
	}
	n, err := e.r.Read(p)
	e.left -= int64(n)
	if errors.Is(err, io.EOF) && e.left > 0 {
		return n, errors.New("file changed during transfer")
	}
	return n, err
}

// handleFileUploadStream receives a streamed attachment from the hub and writes it
// directly to the session's scratch folder without buffering the whole file in memory.
func (d *Daemon) handleFileUploadStream(ctx context.Context, peer bulkstream.Peer, open protocol.StreamOpen) {
	d.streams.ServePush(ctx, peer, open, MaxAttachmentBytes, func(r io.Reader) protocol.StreamDone {
		savedPath, safeName, n, err := SaveScratchAttachmentStream("", open.SessionID, open.Filename, r)
		if err != nil {
			return protocol.StreamDone{OK: false, Error: err.Error()}
		}
		return protocol.StreamDone{
			OK:         true,
			RemotePath: savedPath,
			Filename:   safeName,
			Size:       n,
		}
	})
}
