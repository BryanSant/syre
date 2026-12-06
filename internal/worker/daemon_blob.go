package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/pipeline"
	"github.com/coder/websocket"
)

// Artifact uploads to the hub's blob store (docs/design/factory.md, "Blobs and
// artifacts"; protocol/blob.go). A passed pipeline run's artifacts go over the current
// hub link, whatever its transport: blob.put (the hub answers whether it has the blob
// already: then nothing is sent), chunk frames with a few in flight, blob.put.close, and
// the hub's blob.put.done once the bytes matched the digest. The run reports passed only
// after every upload was confirmed.
//
// A link that drops (the hub slept, the network changed) fails the attempt; the upload
// waits for the next link and starts again, without counting it against the attempts.
// A hub that refuses an upload is retried with backoff blobUploadAttempts times. The
// run's context bounds it all: cancel or syred stopping ends the run.

const (
	// blobWindow is how many chunks may be in flight before the hub acked them.
	blobWindow = 8
	// blobStall fails an attempt whose hub stops answering.
	blobStall = 60 * time.Second
	// blobUploadAttempts is how many refusals an upload survives.
	blobUploadAttempts = 5
	// blobRetryMin and blobRetryMax bound the wait between attempts.
	blobRetryMin = time.Second
	blobRetryMax = 30 * time.Second
)

// errBlobLinkGone: the link carrying an attempt ended.
var errBlobLinkGone = errors.New("the hub link dropped")

// blobRefused is the hub refusing an upload (or failing it).
type blobRefused struct{ msg string }

func (e *blobRefused) Error() string { return "the hub refused the upload: " + e.msg }

// blobLink is one hub link as uploads see it.
type blobLink struct {
	q    *connQueues
	done <-chan struct{}
}

func (l *blobLink) gone() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// push queues a control message (JSON or binary) on the link; false when it is gone.
func (l *blobLink) push(msgType websocket.MessageType, data []byte) bool {
	if l.gone() {
		return false
	}
	return l.q.push(outboundMsg{msgType: msgType, data: data})
}

func (l *blobLink) sendJSON(msgType string, payload any) bool {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return false
	}
	return l.push(websocket.MessageText, raw)
}

// blobUploads is the daemon's upload state: the current link and the open attempts.
type blobUploads struct {
	mu     sync.Mutex
	link   *blobLink
	up     chan struct{} // closed while link is set
	active map[string]*blobAttempt
	// retryMin overrides blobRetryMin (tests).
	retryMin time.Duration
}

// blobAttempt is one upload attempt's answers from the hub.
type blobAttempt struct {
	ready  chan protocol.BlobPutReady
	done   chan protocol.BlobPutDone
	mu     sync.Mutex
	acked  uint64
	signal chan struct{} // capacity 1: acked changed
}

func (b *blobUploads) init() {
	if b.up == nil {
		b.up = make(chan struct{})
	}
	if b.active == nil {
		b.active = map[string]*blobAttempt{}
	}
}

// setLink makes q the uploads' link until connCtx ends.
func (b *blobUploads) setLink(connCtx context.Context, q *connQueues) {
	l := &blobLink{q: q, done: connCtx.Done()}
	b.mu.Lock()
	b.init()
	if b.link == nil {
		close(b.up)
	}
	b.link = l
	b.mu.Unlock()
	go func() {
		<-connCtx.Done()
		b.mu.Lock()
		if b.link == l {
			b.link = nil
			b.up = make(chan struct{})
		}
		b.mu.Unlock()
	}()
}

// waitLink returns the current link, waiting for one.
func (b *blobUploads) waitLink(ctx context.Context) (*blobLink, error) {
	for {
		b.mu.Lock()
		b.init()
		l, up := b.link, b.up
		b.mu.Unlock()
		if l != nil && !l.gone() {
			return l, nil
		}
		retry := time.After(50 * time.Millisecond)
		if l == nil {
			retry = nil
		}
		select {
		case <-up:
		case <-retry:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// deliver routes the hub's answers to their attempt; it reports whether env was one.
func (b *blobUploads) deliver(env protocol.Envelope) bool {
	var id string
	var apply func(a *blobAttempt)
	switch env.Type {
	case protocol.MsgBlobPutReady:
		p, err := protocol.DecodePayload[protocol.BlobPutReady](env)
		if err != nil {
			return true
		}
		id, apply = p.ID, func(a *blobAttempt) { trySend(a.ready, p) }
	case protocol.MsgBlobPutAck:
		p, err := protocol.DecodePayload[protocol.BlobPutAck](env)
		if err != nil {
			return true
		}
		id, apply = p.ID, func(a *blobAttempt) {
			a.mu.Lock()
			a.acked = max(a.acked, p.Seq)
			a.mu.Unlock()
			trySend(a.signal, struct{}{})
		}
	case protocol.MsgBlobPutDone:
		p, err := protocol.DecodePayload[protocol.BlobPutDone](env)
		if err != nil {
			return true
		}
		id, apply = p.ID, func(a *blobAttempt) { trySend(a.done, p) }
	default:
		return false
	}
	b.mu.Lock()
	a := b.active[id]
	b.mu.Unlock()
	if a != nil {
		apply(a)
	}
	return true
}

func trySend[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

// uploadArtifacts puts a passed run's artifacts into the hub's blob store.
func (d *Daemon) uploadArtifacts(ctx context.Context, runID string, arts []pipeline.Artifact) error {
	for _, a := range arts {
		if err := d.blobs.upload(ctx, d, runID, a); err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
	}
	return nil
}

// upload puts one artifact, waiting for links and retrying refusals with backoff.
func (b *blobUploads) upload(ctx context.Context, d *Daemon, runID string, a pipeline.Artifact) error {
	wait := b.retryMin
	if wait <= 0 {
		wait = blobRetryMin
	}
	refusals := 0
	for {
		link, err := b.waitLink(ctx)
		if err != nil {
			return err
		}
		err = b.attempt(ctx, link, runID, a)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var refused *blobRefused
		if errors.As(err, &refused) {
			if refusals++; refusals >= blobUploadAttempts {
				return err
			}
		}
		d.logger.Info("artifact upload interrupted; retrying", "run_id", runID, "artifact", a.Name, "err", err, "in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		wait = min(2*wait, blobRetryMax)
	}
}

// attempt is one try at uploading a on link.
func (b *blobUploads) attempt(ctx context.Context, link *blobLink, runID string, a pipeline.Artifact) error {
	id := ids.UUID()
	at := &blobAttempt{ready: make(chan protocol.BlobPutReady, 1), done: make(chan protocol.BlobPutDone, 1), signal: make(chan struct{}, 1)}
	b.mu.Lock()
	b.init()
	b.active[id] = at
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.active, id)
		b.mu.Unlock()
	}()
	abort := func(err error) error {
		link.sendJSON(protocol.MsgBlobPutAbort, protocol.BlobPutAbort{ID: id, Error: err.Error()})
		return err
	}
	if !link.sendJSON(protocol.MsgBlobPut, protocol.BlobPut{ID: id, RunID: runID, Digest: string(a.Digest), Size: a.Size}) {
		return errBlobLinkGone
	}
	stall := time.NewTimer(blobStall)
	defer stall.Stop()
	select {
	case r := <-at.ready:
		switch {
		case r.Error != "":
			return &blobRefused{msg: r.Error}
		case r.Have:
			return nil
		}
	case <-link.done:
		return errBlobLinkGone
	case <-stall.C:
		return abort(errors.New("the hub did not answer the upload"))
	case <-ctx.Done():
		return abort(ctx.Err())
	}

	f, err := os.Open(a.File)
	if err != nil {
		return abort(err)
	}
	defer f.Close()
	buf := make([]byte, protocol.MaxBlobChunk)
	var seq uint64
	var sent int64
	for {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			// Wait for room in the window.
			for {
				at.mu.Lock()
				acked := at.acked
				at.mu.Unlock()
				if seq-acked < blobWindow {
					break
				}
				stall.Reset(blobStall)
				select {
				case <-at.signal:
				case dn := <-at.done:
					return &blobRefused{msg: dn.Error}
				case <-link.done:
					return errBlobLinkGone
				case <-stall.C:
					return abort(errors.New("the hub stopped acknowledging the upload"))
				case <-ctx.Done():
					return abort(ctx.Err())
				}
			}
			seq++
			frame, err := protocol.EncodeBlobChunk(id, seq, buf[:n])
			if err != nil {
				return abort(err)
			}
			if !link.push(websocket.MessageBinary, frame) {
				return errBlobLinkGone
			}
			sent += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return abort(rerr)
		}
	}
	if sent != a.Size {
		return abort(fmt.Errorf("%s changed since it was hashed (%d bytes, not %d)", a.Path, sent, a.Size))
	}
	if !link.sendJSON(protocol.MsgBlobPutClose, protocol.BlobPutClose{ID: id, Chunks: seq, Bytes: sent}) {
		return errBlobLinkGone
	}
	// The hub checks the digest once the last chunk is written: allow for a large blob.
	stall.Reset(blobStall + time.Duration(a.Size>>20)*time.Second/4)
	select {
	case dn := <-at.done:
		if !dn.OK {
			return &blobRefused{msg: dn.Error}
		}
		return nil
	case <-link.done:
		return errBlobLinkGone
	case <-stall.C:
		return abort(errors.New("the hub did not confirm the upload"))
	case <-ctx.Done():
		return abort(ctx.Err())
	}
}
