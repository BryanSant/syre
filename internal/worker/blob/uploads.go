// Package blob is the blob domain's syred side: uploads to the hub's blob store
// (docs/design/factory.md, "Blobs and artifacts"; protocol/blob.go; the hub's side is
// internal/blob). A passed pipeline run's artifacts go over the current hub link,
// whatever its transport: blob.put (the hub answers whether it has the blob
// already: then nothing is sent), chunk frames with a few in flight, blob.put.close, and
// the hub's blob.put.done once the bytes matched the digest. The run reports passed only
// after every upload was confirmed.
//
// A link that drops (the hub slept, the network changed) fails the attempt; the upload
// waits for the next link and starts again, without counting it against the attempts.
// Any other failure (a refusal, a hub that stops answering, a file that changed) is
// retried with backoff, blobAttempts tries in all (links.retry). The run's context
// bounds it all: cancel or syred stopping ends the run.
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/worker/ackwindow"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

const (
	// blobWindow is how many chunks may be in flight before the hub acked them.
	blobWindow = 8
	// blobStall fails an attempt whose hub stops answering.
	blobStall = 60 * time.Second
	// blobAttempts is how many failed attempts (not counting dropped links) an upload or
	// download makes before it fails.
	blobAttempts = 5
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
	l    hublink.Link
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
	return l.l.Push(msgType, data)
}

func (l *blobLink) sendJSON(msgType string, payload any) bool {
	raw, err := protocol.NewEnvelope(msgType, "", payload)
	if err != nil {
		return false
	}
	return l.push(websocket.MessageText, raw)
}

// links follows the daemon's current hub link.
type links struct {
	mu   sync.Mutex
	link *blobLink
	up   chan struct{} // closed while link is set
}

// set makes hl the current link until it ends.
func (k *links) set(hl hublink.Link) {
	l := &blobLink{l: hl, done: hl.Done()}
	k.mu.Lock()
	if k.up == nil {
		k.up = make(chan struct{})
	}
	if k.link == nil {
		close(k.up)
	}
	k.link = l
	k.mu.Unlock()
	go func() {
		<-l.done
		k.mu.Lock()
		if k.link == l {
			k.link = nil
			k.up = make(chan struct{})
		}
		k.mu.Unlock()
	}()
}

// wait returns the current link, waiting for one.
func (k *links) wait(ctx context.Context) (*blobLink, error) {
	for {
		k.mu.Lock()
		if k.up == nil {
			k.up = make(chan struct{})
		}
		l, up := k.link, k.up
		k.mu.Unlock()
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

// retry runs try on the current hub link until it succeeds, waiting for a link while
// there is none and backing off from retryMin (0: blobRetryMin) between attempts. A
// dropped link waits for the next one; anything else (a refusal, a stall, bytes that do
// not match) counts against blobAttempts. what and attrs name it in the log.
func (k *links) retry(ctx context.Context, retryMin time.Duration, logger *slog.Logger, what string, attrs []any, try func(*blobLink) error) error {
	wait := retryMin
	if wait <= 0 {
		wait = blobRetryMin
	}
	failures := 0
	for {
		link, err := k.wait(ctx)
		if err != nil {
			return err
		}
		err = try(link)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, errBlobLinkGone) {
			if failures++; failures >= blobAttempts {
				return err
			}
		}
		logger.Info(what+" interrupted; retrying", append(attrs, "err", err, "in", wait)...)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		wait = min(2*wait, blobRetryMax)
	}
}

// Uploader is the daemon's upload state: the current link and the open attempts.
type Uploader struct {
	links  links
	mu     sync.Mutex
	active map[string]*blobAttempt
	logger *slog.Logger
	// RetryMin overrides the shortest wait between attempts (tests).
	RetryMin time.Duration
}

// New returns the uploader, registered with r: it takes the hub's blob.put.ready,
// blob.put.ack and blob.put.done, and each new hub link.
func New(r *hublink.Registry, logger *slog.Logger) *Uploader {
	if logger == nil {
		logger = slog.Default()
	}
	b := &Uploader{logger: logger}
	b.init()
	for _, t := range []string{protocol.MsgBlobPutReady, protocol.MsgBlobPutAck, protocol.MsgBlobPutDone} {
		r.Handle(t, func(_ context.Context, env protocol.Envelope) { b.deliver(env) })
	}
	r.OnLink(b.links.set)
	return b
}

// blobAttempt is one upload attempt's answers from the hub.
type blobAttempt struct {
	ready chan protocol.BlobPutReady
	done  chan protocol.BlobPutDone
	// win is the hub's acks; a blob.put.done that fails the upload fails it too.
	win *ackwindow.Window
}

func (b *Uploader) init() {
	if b.active == nil {
		b.active = map[string]*blobAttempt{}
	}
}

// deliver routes the hub's answers to their attempt; it reports whether env was one.
func (b *Uploader) deliver(env protocol.Envelope) bool {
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
		id, apply = p.ID, func(a *blobAttempt) { a.win.Ack(p.Seq) }
	case protocol.MsgBlobPutDone:
		p, err := protocol.DecodePayload[protocol.BlobPutDone](env)
		if err != nil {
			return true
		}
		id, apply = p.ID, func(a *blobAttempt) {
			trySend(a.done, p)
			if !p.OK {
				a.win.Fail(&blobRefused{msg: p.Error})
			}
		}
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

// File is one file to put into the hub's blob store: its name (for messages), repo
// path, absolute path on this machine, digest ("sha256:…") and size.
type File struct {
	Name, Path, File string
	Digest           string
	Size             int64
}

// Upload puts f into the hub's blob store for scope (the pipeline run it belongs to:
// the hub accepts uploads only for work running here), waiting for links and retrying
// with backoff (links.retry). It returns once the hub confirmed the blob.
func (b *Uploader) Upload(ctx context.Context, scope string, f File) error {
	return b.links.retry(ctx, b.RetryMin, b.logger, "blob upload", []any{"scope", scope, "file", f.Name}, func(link *blobLink) error {
		return b.attempt(ctx, link, scope, f)
	})
}

// attempt is one try at uploading a on link.
func (b *Uploader) attempt(ctx context.Context, link *blobLink, scope string, a File) error {
	id := ids.UUID()
	at := &blobAttempt{ready: make(chan protocol.BlobPutReady, 1), done: make(chan protocol.BlobPutDone, 1), win: ackwindow.New()}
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
	enc := protocol.TransferEncodingNone
	if link.l.Compresses() {
		enc = encoding.ChooseFile(a.File)
	}
	if !link.sendJSON(protocol.MsgBlobPut, protocol.BlobPut{ID: id, Scope: scope, Digest: a.Digest, Size: a.Size, Encoding: enc}) {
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
	var seq uint64
	var sent int64
	mapWaitErr := func(err error) error {
		var refused *blobRefused
		switch {
		case errors.As(err, &refused):
			return err
		case errors.Is(err, ackwindow.ErrGone):
			return errBlobLinkGone
		case errors.Is(err, ackwindow.ErrStalled):
			return abort(errors.New("the hub stopped acknowledging the upload"))
		}
		return abort(err)
	}
	cw := &uploadChunkWriter{
		flush: func(chunk []byte) error {
			if err := at.win.Wait(ctx, seq, blobWindow, blobStall, link.done); err != nil {
				return mapWaitErr(err)
			}
			seq++
			frame, err := protocol.EncodeBlobChunk(id, seq, chunk)
			if err != nil {
				return abort(err)
			}
			if err := link.l.PushBulk(ctx, frame); err != nil {
				if link.gone() || ctx.Err() == nil {
					return errBlobLinkGone
				}
				return abort(err)
			}
			sent += int64(len(chunk))
			return nil
		},
	}
	ew, err := encoding.NewWriter(cw, enc, 0)
	if err != nil {
		return abort(err)
	}
	decoded, err := io.Copy(ew, f)
	if err != nil {
		_ = ew.Close() // the copy's error is the one reported
	} else if err = ew.Close(); err == nil {
		err = cw.Flush()
	}
	if err != nil {
		if cw.err != nil {
			return cw.err // a chunk could not go: flush said why, and told the hub if it must
		}
		return abort(err) // reading or encoding the file failed
	}
	if decoded != a.Size {
		return abort(fmt.Errorf("%s changed since it was hashed (%d bytes, not %d)", a.Path, decoded, a.Size))
	}
	// Wait for the hub to acknowledge the last chunk before sending blob.put.close on
	// the control link so close never overtakes the final chunk on the bulk socket.
	if err := at.win.Wait(ctx, seq, 1, blobStall, link.done); err != nil {
		return mapWaitErr(err)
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

// uploadChunkWriter cuts what is written to it into chunks of protocol.MaxBlobChunk and
// hands each to flush. Once flush fails nothing more is sent: err is that failure.
type uploadChunkWriter struct {
	buf   []byte
	flush func([]byte) error
	err   error
}

func (w *uploadChunkWriter) Write(p []byte) (int, error) {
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

func (w *uploadChunkWriter) Flush() error {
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
