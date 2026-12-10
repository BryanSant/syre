package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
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
	if err := s.fleet.Reply(ctx, from, protocol.MsgBlobGetReady, protocol.BlobGetReady{ID: p.ID, Size: info.Size}); err != nil {
		s.endGet(dl)
		_ = rc.Close() // opened for reading only: closing it cannot lose data
		return
	}
	started := s.bg.Go(func(hub context.Context) {
		stop := context.AfterFunc(hub, cancel)
		defer stop()
		s.stream(hub, dctx, dl, rc)
	})
	if !started {
		s.endGet(dl)
		_ = rc.Close() // opened for reading only: closing it cannot lose data
	}
}

// stream sends a blob's bytes in data frames, keeping at most downloadWindow unacked,
// then blob.get.done. ctx ends the download; hub is the hub's lifetime, which bounds
// telling the machine how it ended.
func (s *Service) stream(hub, ctx context.Context, dl *download, rc io.ReadCloser) {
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
	buf := make([]byte, protocol.MaxBlobChunk)
	var acked uint64
	stall := time.NewTimer(downloadStall)
	defer stall.Stop()
	for {
		n, rerr := io.ReadFull(rc, buf)
		if n > 0 {
			for done.Chunks-acked >= downloadWindow {
				stall.Reset(downloadStall)
				select {
				case a := <-dl.acked:
					acked = max(acked, a)
				case <-stall.C:
					finish("the machine stopped acknowledging the download")
					return
				case <-ctx.Done():
					return
				}
			}
			frame, err := protocol.EncodeBlobData(dl.id, done.Chunks+1, buf[:n])
			if err != nil {
				finish(err.Error())
				return
			}
			sctx, cancel := context.WithTimeout(ctx, downloadStall)
			err = s.fleet.ReplyFrame(sctx, dl.link, frame)
			cancel()
			if err != nil {
				return // the link is gone or stuck: the machine asks again
			}
			done.Chunks++
			done.Bytes += int64(n)
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			finish("reading the blob failed: " + rerr.Error())
			return
		}
	}
	s.Keep(dl.digest)
	finish("")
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
