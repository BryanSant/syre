package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
)

// Uploads machines make into the store over their links (protocol/blob.go).
//
// syred puts a passing pipeline run's artifacts here before it reports the run passed,
// on whatever link it has: blob.put names the digest and size and the scope it is for
// (an upload is accepted only for a run running on that machine: UploadScope), the hub
// answers whether it already has the blob, then writes each chunk frame into the store
// as it arrives (through a pipe into Store.Put, which hashes as it writes) and acks it,
// and on blob.put.close answers blob.put.done once the bytes matched the digest and the
// blob is in place. A link that drops aborts its uploads; nothing partial is kept.

// uploadsPerLink bounds the uploads one machine link may have open at once.
const uploadsPerLink = 4

// ackTimeout bounds how long acking a chunk may wait for room on the link.
const ackTimeout = 10 * time.Second

// uploadIdle ends an upload whose machine sent nothing for it this long (longer than
// syred's own stall timer, after which it gives up and retries with a new upload): an
// abandoned upload otherwise holds one of its link's uploadsPerLink and a store Put.
const uploadIdle = 2 * time.Minute

type upload struct {
	id     string
	link   fleet.Link
	digest Digest
	size   int64
	pw     *io.PipeWriter
	result chan error // the store's Put outcome, once
	seq    uint64
	bytes  int64
	// stored: the store already finished (another upload of the digest won); further
	// chunks are acknowledged and dropped.
	stored bool
	// idle fails the upload when nothing arrives for it (Service.idle); each chunk
	// resets it, and taking the upload stops it.
	idle *time.Timer
}

// onPut opens an upload, or answers that the blob is there already or why not.
func (s *Service) onPut(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobPut](env)
	if err != nil {
		return
	}
	answer := func(r protocol.BlobPutReady) {
		r.ID = p.ID
		// A lost answer only makes the machine wait out its stall timer and ask again.
		_ = s.fleet.Reply(ctx, from, protocol.MsgBlobPutReady, r)
	}
	refuse := func(format string, args ...any) { answer(protocol.BlobPutReady{Error: fmt.Sprintf(format, args...)}) }
	switch {
	case s.store == nil:
		refuse("this hub has no blob store")
		return
	case len(p.ID) != protocol.FrameTaskIDSize:
		refuse("an upload id is %d characters", protocol.FrameTaskIDSize)
		return
	}
	dg, err := ParseDigest(p.Digest)
	if err != nil {
		refuse("%v", err)
		return
	}
	if s.scope == nil || !s.scope.AcceptsUpload(ctx, from.Machine, p.Scope) {
		refuse("this machine has no work %q that uploads blobs", p.Scope)
		return
	}
	if p.Size < 0 || s.max > 0 && p.Size > s.max {
		refuse("the blob is %d bytes; this hub accepts at most %d", p.Size, s.max)
		return
	}
	enc := p.Encoding
	if enc == "" {
		enc = protocol.TransferEncodingNone
	}
	if !encoding.Valid(enc) {
		refuse("unknown blob encoding %q", enc)
		return
	}
	if _, err := s.store.Stat(ctx, dg); err == nil {
		s.Keep(dg)
		answer(protocol.BlobPutReady{Have: true})
		return
	}
	pr, pw := io.Pipe()
	dec, err := encoding.NewReader(pr, enc, max(p.Size, 1))
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		refuse("%v", err)
		return
	}
	u := &upload{id: p.ID, link: from, digest: dg, size: p.Size, pw: pw, result: make(chan error, 1)}
	s.mu.Lock()
	open := 0
	for _, o := range s.uploads {
		if o.link == from {
			open++
		}
	}
	_, dup := s.uploads[p.ID]
	if !dup && open < uploadsPerLink {
		s.uploads[p.ID] = u
		u.idle = time.AfterFunc(s.idle, func() {
			why := fmt.Sprintf("nothing arrived for the upload in %s", s.idle)
			if !s.bg.Go(func(ctx context.Context) { s.fail(ctx, u, why) }) {
				s.drop(u, errShuttingDown)
			}
		})
	}
	s.mu.Unlock()
	switch {
	case dup:
		refuse("upload %s is already open", p.ID)
		return
	case open >= uploadsPerLink:
		refuse("this machine already has %d uploads open", open)
		return
	}
	started := s.bg.Go(func(ctx context.Context) {
		// The hub's shutdown ends a Put still waiting for chunks: no ctx unblocks a read
		// of the pipe, closing it does.
		stop := context.AfterFunc(ctx, func() { pr.CloseWithError(errShuttingDown) })
		defer stop()
		defer dec.Close()
		_, err := s.store.Put(ctx, dg, p.Size, dec)
		if err == nil {
			err = errPutEnded
		}
		pr.CloseWithError(err)
		if errors.Is(err, errPutEnded) {
			err = nil
		}
		u.result <- err
	})
	if !started {
		_ = dec.Close()
		s.drop(u, errShuttingDown)
		refuse("%v", errShuttingDown)
		return
	}
	answer(protocol.BlobPutReady{})
}

var (
	// errPutEnded closes an upload's pipe once the store finished reading it.
	errPutEnded = errors.New("the blob is stored")
	// errShuttingDown ends an upload the hub's shutdown overtook.
	errShuttingDown = errors.New("the hub is shutting down")
)

// drop ends an upload without telling the machine (its stall timer retries it).
func (s *Service) drop(u *upload, why error) {
	if s.take(u.link, u.id) != nil {
		u.pw.CloseWithError(why)
	}
}

// onChunk writes one chunk of an open upload into the store and acks it.
func (s *Service) onChunk(ctx context.Context, from fleet.Link, raw []byte) {
	id, seq, data, err := protocol.DecodeBlobChunk(raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	u := s.uploads[id]
	s.mu.Unlock()
	if u == nil || u.link != from {
		return
	}
	if seq != u.seq+1 {
		s.fail(ctx, u, fmt.Sprintf("chunk %d arrived after chunk %d", seq, u.seq))
		return
	}
	u.idle.Reset(s.idle)
	u.seq, u.bytes = seq, u.bytes+int64(len(data))
	if !u.stored {
		if _, err := u.pw.Write(data); err != nil {
			// The store stopped reading: it has the blob already, or it failed.
			if perr := <-u.result; perr != nil {
				s.fail(ctx, u, perr.Error())
				return
			}
			u.stored = true
		}
	}
	actx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	if s.fleet.Reply(actx, from, protocol.MsgBlobPutAck, protocol.BlobPutAck{ID: id, Seq: seq}) != nil {
		s.fail(ctx, u, "the machine's link is not taking acks")
	}
}

// onPutClose finishes an upload: the store checks the bytes against the digest and the
// machine is told the outcome.
func (s *Service) onPutClose(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobPutClose](env)
	if err != nil {
		return
	}
	u := s.take(from, p.ID)
	if u == nil {
		return
	}
	if p.Chunks != u.seq || p.Bytes != u.bytes {
		why := fmt.Sprintf("the hub received %d chunks of %d bytes, not %d of %d", u.seq, u.bytes, p.Chunks, p.Bytes)
		u.pw.CloseWithError(errors.New(why))
		s.answer(ctx, from, protocol.BlobPutDone{ID: u.id, Error: why})
		return
	}
	// The store checks the digest and fsyncs: off the link's read loop.
	started := s.bg.Go(func(ctx context.Context) {
		var err error
		if !u.stored {
			_ = u.pw.Close() // a PipeWriter's Close returns nil
			err = <-u.result
		}
		done := protocol.BlobPutDone{ID: u.id, OK: err == nil}
		if err != nil {
			done.Error = err.Error()
			s.logger.Warn("blob upload failed", "worker_id", from.Machine, "digest", u.digest, "err", err)
		} else {
			s.Keep(u.digest)
		}
		s.answer(ctx, from, done)
	})
	if !started {
		u.pw.CloseWithError(errShuttingDown) // the machine's stall timer retries it
	}
}

// onPutAbort drops an upload the machine gave up on.
func (s *Service) onPutAbort(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.BlobPutAbort](env)
	if err != nil {
		return
	}
	if u := s.take(from, p.ID); u != nil {
		u.pw.CloseWithError(errors.New("the machine aborted the upload: " + p.Error))
	}
}

// answer tells the machine how an upload ended, waiting a while for room on its link (a
// lost answer would leave syred waiting for it).
func (s *Service) answer(ctx context.Context, to fleet.Link, done protocol.BlobPutDone) {
	ctx, cancel := context.WithTimeout(ctx, ackTimeout)
	defer cancel()
	if err := s.fleet.Reply(ctx, to, protocol.MsgBlobPutDone, done); err != nil {
		// syred stops waiting at its stall timer and retries the upload.
		s.logger.Warn("blob upload: could not tell the machine how it ended", "machine", to.Machine, "upload", done.ID, "ok", done.OK, "err", err)
	}
}

// fail ends an upload with an error the machine is told.
func (s *Service) fail(ctx context.Context, u *upload, why string) {
	if s.take(u.link, u.id) == nil {
		return
	}
	u.pw.CloseWithError(errors.New(why))
	if err := s.fleet.Reply(ctx, u.link, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: u.id, Error: why}); err != nil {
		// syred stops waiting at its stall timer and retries the upload.
		s.logger.Warn("blob upload: could not tell the machine it failed", "machine", u.link.Machine, "upload", u.id, "why", why, "err", err)
	}
}

// take removes and returns link's upload id (nil when it has none).
func (s *Service) take(link fleet.Link, id string) *upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[id]
	if u == nil || u.link != link {
		return nil
	}
	delete(s.uploads, id)
	u.idle.Stop()
	return u
}

// abortLink drops the uploads and downloads of a link that ended.
func (s *Service) abortLink(_ context.Context, link fleet.Link) {
	s.mu.Lock()
	var gone []*upload
	for id, u := range s.uploads {
		if u.link == link {
			gone = append(gone, u)
			delete(s.uploads, id)
			u.idle.Stop()
		}
	}
	for _, dl := range s.gets {
		if dl.link == link {
			dl.cancel()
		}
	}
	s.mu.Unlock()
	for _, u := range gone {
		u.pw.CloseWithError(errors.New("the machine's link ended"))
	}
}

// OpenUploads is how many uploads are in progress.
func (s *Service) OpenUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}
