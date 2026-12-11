package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
)

// Downloads machines make from the store over their links (protocol/blob.go).
//
// A deploy's target fetches each service's artifact on whatever link it has: blob.get
// names the digest and the scope it is for (a download is served only for work on that
// machine that needs the blob: DownloadScope), the hub answers with the blob's size and
// streams it in data frames, a few in flight, each acked by the machine, then says how
// many frames and bytes it sent (blob.get.done). The machine checks the bytes against the
// digest. A link that drops ends its downloads; the machine asks again on its next link.

// DownloadScope says whether a machine may fetch blob d for scope (a deploy's id): the
// work runs on that machine and needs the blob.
type DownloadScope interface {
	AcceptsDownload(ctx context.Context, machine, scope string, d Digest) bool
}

const (
	// downloadsPerLink bounds the downloads one machine link may have open at once.
	downloadsPerLink = 4
	// downloadWindow is how many data frames may be in flight before the machine acked
	// them.
	downloadWindow = 8
	// downloadStall ends a download whose machine stops acking.
	downloadStall = 60 * time.Second
)

type download struct {
	id     string
	link   fleet.Link
	digest Digest
	cancel context.CancelFunc
	acked  chan uint64 // the highest seq acked, latest only
}

// onGet starts a download, or answers why not.
func (s *Service) onGet(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobGet](env)
	if err != nil {
		return
	}
	refuse := func(format string, args ...any) {
		// A lost answer only makes the machine wait out its stall timer and ask again.
		_ = s.fleet.Reply(ctx, from, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Error: fmt.Sprintf(format, args...)})
	}
	switch {
	case s.store == nil:
		refuse("this hub has no blob store")
		return
	case len(p.ID) != protocol.FrameTaskIDSize:
		refuse("a download id is %d characters", protocol.FrameTaskIDSize)
		return
	}
	dg, err := ParseDigest(p.Digest)
	if err != nil {
		refuse("%v", err)
		return
	}
	if s.downloads == nil || !s.downloads.AcceptsDownload(ctx, from.Machine, p.Scope, dg) {
		refuse("%s is not a blob that work %s on this machine needs", dg, p.Scope)
		return
	}
	rc, info, err := s.store.Get(ctx, dg)
	if err != nil {
		refuse("%s is not in the hub's blob store", dg)
		return
	}
	dctx, cancel := context.WithCancel(context.Background()) // ended by endGet, the link, or the hub's shutdown
	dl := &download{id: p.ID, link: from, digest: dg, cancel: cancel, acked: make(chan uint64, 1)}
	s.mu.Lock()
	open := 0
	for _, o := range s.gets {
		if o.link == from {
			open++
		}
	}
	_, dup := s.gets[p.ID]
	if !dup && open < downloadsPerLink {
		s.gets[p.ID] = dl
	}
	s.mu.Unlock()
	if dup || open >= downloadsPerLink {
		cancel()
		_ = rc.Close() // opened for reading only: closing it cannot lose data
		if dup {
			refuse("download %s is already open", p.ID)
		} else {
			refuse("this machine already has %d downloads open", open)
		}
		return
	}
	var head []byte
	if info.Size > 0 && from.Compresses {
		buf := make([]byte, min(int64(encoding.SampleSize), info.Size))
		n, rerr := io.ReadFull(rc, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			s.endGet(dl)
			_ = rc.Close()
			refuse("reading the blob failed: %v", rerr)
			return
		}
		head = buf[:n]
	}
	enc := protocol.TransferEncodingNone
	if from.Compresses {
		enc = encoding.Choose("", head, info.Size)
	}
	if err := s.fleet.Reply(ctx, from, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Size: info.Size, Encoding: enc}); err != nil {
		s.endGet(dl)
		_ = rc.Close() // opened for reading only: closing it cannot lose data
		return
	}
	started := s.bg.Go(func(hub context.Context) {
		stop := context.AfterFunc(hub, cancel)
		defer stop()
		s.stream(hub, dctx, dl, head, rc, enc)
	})
	if !started {
		s.endGet(dl)
		_ = rc.Close() // opened for reading only: closing it cannot lose data
	}
}

// stream sends a blob's bytes (encoded with enc) in data frames, keeping at most
// downloadWindow unacked, then waits for the final ack before sending blob.get.done so
// cross-socket ordering with the bulk WebSocket is preserved.
func (s *Service) stream(hub, ctx context.Context, dl *download, head []byte, rc io.ReadCloser, enc protocol.TransferEncoding) {
	defer func() { _ = rc.Close() }() // opened for reading only: closing it cannot lose data
	defer s.endGet(dl)
	done := protocol.BlobGetDone{ID: dl.id}
	finish := func(errMsg string) {
		done.Error = errMsg
		rctx, cancel := context.WithTimeout(hub, ackTimeout)
		defer cancel()
		// A lost answer only makes the machine wait out its stall timer and ask again.
		_ = s.fleet.Reply(rctx, dl.link, protocol.MsgBlobGetDone, done)
	}
	var acked uint64
	stall := time.NewTimer(downloadStall)
	defer stall.Stop()
	waitWindow := func(window uint64) error {
		for done.Chunks-acked >= window {
			stall.Reset(downloadStall)
			select {
			case a := <-dl.acked:
				acked = max(acked, a)
			case <-stall.C:
				return errors.New("the machine stopped acknowledging the download")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	var linkErr error
	cw := &blobChunkWriter{
		flush: func(chunk []byte) error {
			if err := waitWindow(downloadWindow); err != nil {
				return err
			}
			frame, err := protocol.EncodeBlobData(dl.id, done.Chunks+1, chunk)
			if err != nil {
				return err
			}
			sctx, cancel := context.WithTimeout(ctx, downloadStall)
			err = s.fleet.ReplyFrame(sctx, dl.link, frame)
			cancel()
			if err != nil {
				linkErr = err
				return err
			}
			done.Chunks++
			done.Bytes += int64(len(chunk))
			return nil
		},
	}
	ew, err := encoding.NewWriter(cw, enc, 0)
	if err != nil {
		finish(err.Error())
		return
	}
	var src io.Reader = rc
	if len(head) > 0 {
		src = io.MultiReader(bytes.NewReader(head), rc)
	}
	// failed ends a download that stopped early: silently when the link is gone or
	// stuck (the machine asks again), with the sender's own reason when a frame could
	// not go, else with what went wrong reading or encoding the blob.
	failed := func(what string, err error) {
		switch {
		case linkErr != nil || ctx.Err() != nil:
		case cw.err != nil:
			finish(cw.err.Error())
		default:
			finish(what + err.Error())
		}
	}
	if _, err := io.Copy(ew, src); err != nil {
		_ = ew.Close() // the copy's error is the one reported
		failed("reading the blob failed: ", err)
		return
	}
	if err := ew.Close(); err != nil {
		failed("", err)
		return
	}
	if err := cw.Flush(); err != nil {
		failed("", err)
		return
	}
	// Wait until the machine acknowledged the last data frame before sending blob.get.done
	// on the control link so done never overtakes the final chunk on the bulk socket.
	if err := waitWindow(1); err != nil {
		if ctx.Err() != nil {
			return
		}
		finish(err.Error())
		return
	}
	s.Keep(dl.digest)
	finish("")
}

// blobChunkWriter cuts what is written to it into chunks of protocol.MaxBlobChunk and
// hands each to flush. Once flush fails nothing more is sent: err is that failure.
type blobChunkWriter struct {
	buf   []byte
	flush func([]byte) error
	err   error
}

func (w *blobChunkWriter) Write(p []byte) (int, error) {
	if w.buf == nil {
		w.buf = make([]byte, 0, protocol.MaxBlobChunk)
	}
	total := len(p)
	for len(p) > 0 {
		room := protocol.MaxBlobChunk - len(w.buf)
		take := min(room, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) == protocol.MaxBlobChunk {
			if err := w.Flush(); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (w *blobChunkWriter) Flush() error {
	if w.err != nil {
		return w.err
	}
	if len(w.buf) == 0 {
		return nil
	}
	w.err = w.flush(w.buf)
	w.buf = w.buf[:0]
	return w.err
}

// onGetAck records how far a machine got.
func (s *Service) onGetAck(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobGetAck](env)
	if err != nil {
		return
	}
	s.mu.Lock()
	dl := s.gets[p.ID]
	s.mu.Unlock()
	if dl == nil || dl.link != from {
		return
	}
	for {
		select {
		case dl.acked <- p.Seq:
			return
		default:
		}
		select {
		case prev := <-dl.acked:
			p.Seq = max(p.Seq, prev)
		default:
		}
	}
}

// onGetAbort ends a download the machine gave up on.
func (s *Service) onGetAbort(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobGetAbort](env)
	if err != nil {
		return
	}
	s.mu.Lock()
	dl := s.gets[p.ID]
	s.mu.Unlock()
	if dl != nil && dl.link == from {
		dl.cancel()
	}
}

// endGet forgets a download.
func (s *Service) endGet(dl *download) {
	dl.cancel()
	s.mu.Lock()
	if s.gets[dl.id] == dl {
		delete(s.gets, dl.id)
	}
	s.mu.Unlock()
}

// OpenDownloads is how many downloads are in progress.
func (s *Service) OpenDownloads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.gets)
}
