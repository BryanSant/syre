package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/transfer/encoding"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

// Downloads from the hub's blob store (protocol/blob.go): a deploy's target fetches each
// service's artifact on its current link with blob.get, scoped to the deploy. The hub
// streams the blob in data frames, which are acked as they are written to a temporary
// file beside the destination; the file takes its name only once its bytes match the
// digest. A link that drops fails the attempt: the download waits for the next link and
// starts again, without counting it against the attempts. A hub that refuses is retried
// with backoff a few times. The caller's context bounds it all.

// getData is how many data frames may wait for the downloader before frames are dropped
// (the hub keeps at most its window in flight, so none should be).
const getData = 32

// Downloader is the daemon's download state: the current link and the open attempts.
type Downloader struct {
	links  links
	mu     sync.Mutex
	active map[string]*getAttempt
	logger *slog.Logger
	// RetryMin overrides the shortest wait between attempts (tests).
	RetryMin time.Duration
}

type getAttempt struct {
	ready chan protocol.BlobGetReady
	done  chan protocol.BlobGetDone
	data  chan dataFrame
}

type dataFrame struct {
	seq  uint64
	data []byte
}

// NewDownloader returns the downloader, registered with r: it takes the hub's
// blob.get.ready, blob.get.done and blob data frames, and each new hub link.
func NewDownloader(r *hublink.Registry, logger *slog.Logger) *Downloader {
	if logger == nil {
		logger = slog.Default()
	}
	d := &Downloader{logger: logger, active: map[string]*getAttempt{}}
	r.Handle(protocol.MsgBlobGetReady, func(_ context.Context, env protocol.Envelope) {
		if p, err := protocol.DecodePayload[protocol.BlobGetReady](env); err == nil {
			if a := d.attempt(p.ID); a != nil {
				trySend(a.ready, p)
			}
		}
	})
	r.Handle(protocol.MsgBlobGetDone, func(_ context.Context, env protocol.Envelope) {
		if p, err := protocol.DecodePayload[protocol.BlobGetDone](env); err == nil {
			if a := d.attempt(p.ID); a != nil {
				trySend(a.done, p)
			}
		}
	})
	r.HandleFrame(protocol.FrameBlobData, func(_ context.Context, frame []byte) {
		id, seq, data, err := protocol.DecodeBlobData(frame)
		if err != nil {
			return
		}
		if a := d.attempt(id); a != nil {
			trySend(a.data, dataFrame{seq: seq, data: append([]byte(nil), data...)})
		}
	})
	r.OnLink(d.links.set)
	return d
}

func (d *Downloader) attempt(id string) *getAttempt {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active[id]
}

// Download fetches the blob digest into the file dst (mode 0600), for scope (the deploy
// it belongs to: the hub serves only blobs that work on this machine needs), waiting for
// links and retrying with backoff (links.retry). dst exists only once its bytes matched
// the digest. It returns the blob's size.
func (d *Downloader) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	dg, err := blob.ParseDigest(digest)
	if err != nil {
		return 0, err
	}
	var n int64
	err = d.links.retry(ctx, d.RetryMin, d.logger, "blob download", []any{"scope", scope, "digest", dg}, func(link *blobLink) error {
		var err error
		n, err = d.get(ctx, link, scope, dg, dst)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// get is one try at fetching dg on link.
func (d *Downloader) get(ctx context.Context, link *blobLink, scope string, dg blob.Digest, dst string) (int64, error) {
	id := ids.UUID()
	at := &getAttempt{ready: make(chan protocol.BlobGetReady, 1), done: make(chan protocol.BlobGetDone, 1), data: make(chan dataFrame, getData)}
	d.mu.Lock()
	d.active[id] = at
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.active, id)
		d.mu.Unlock()
	}()
	g := &getRun{link: link, id: id, at: at}
	if !link.sendJSON(protocol.MsgBlobGet, protocol.BlobGet{ID: id, Scope: scope, Digest: string(dg)}) {
		return 0, errBlobLinkGone
	}
	g.stall = time.NewTimer(blobStall)
	defer g.stall.Stop()
	size, enc, err := g.awaitReady(ctx)
	if err != nil {
		return 0, err
	}
	if !encoding.Valid(enc) {
		return 0, g.abort(fmt.Errorf("unknown blob encoding %q", enc))
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, g.abort(err)
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".part-*")
	if err != nil {
		return 0, g.abort(err)
	}
	tmp := f.Name()
	kept := false
	defer func() {
		if !kept {
			// The attempt failed: the partial file is thrown away, and a leftover is
			// harmless (it never takes the destination's name).
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	pr, pw := io.Pipe()
	dec, err := encoding.NewReader(pr, enc, max(size, 1))
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return 0, g.abort(err)
	}
	h := blob.NewHasher()
	type copyRes struct {
		n   int64
		err error
	}
	copied := make(chan copyRes, 1)
	go func() {
		defer dec.Close()
		n, cerr := io.Copy(io.MultiWriter(f, h), dec)
		_ = pr.CloseWithError(errors.New("decoder stopped"))
		copied <- copyRes{n: n, err: cerr}
	}()
	var copyOnce sync.Once
	var copyResult copyRes
	waitCopy := func() (int64, error) {
		copyOnce.Do(func() { copyResult = <-copied })
		return copyResult.n, copyResult.err
	}
	defer func() {
		if !kept {
			_ = pw.CloseWithError(errors.New("download aborted"))
			_, _ = waitCopy()
		}
	}()
	g.f, g.h, g.pw, g.copied = f, h, pw, waitCopy
	for {
		g.stall.Reset(blobStall)
		select {
		case fr := <-at.data:
			if err := g.write(fr); err != nil {
				return 0, g.abort(err)
			}
			continue
		case dn := <-at.done:
			if err := g.finish(dn, size, dg); err != nil {
				return 0, err
			}
			if err := atomicfile.Replace(tmp, dst); err != nil {
				return 0, err
			}
			kept = true
			return g.decoded, nil
		case <-link.done:
			return 0, errBlobLinkGone
		case <-g.stall.C:
			return 0, g.abort(errors.New("the hub stopped sending the download"))
		case <-ctx.Done():
			return 0, g.abort(ctx.Err())
		}
	}
}

// getRun is one download attempt's state: the link and the attempt's channels, the
// stall timer, and the partial file with the bytes written and hashed so far.
type getRun struct {
	link    *blobLink
	id      string
	at      *getAttempt
	stall   *time.Timer
	f       *os.File
	h       *blob.Hasher
	pw      *io.PipeWriter
	copied  func() (int64, error)
	seq     uint64
	got     int64 // encoded wire bytes received
	decoded int64 // decoded bytes written to f
}

// abort tells the hub the attempt is given up and returns err.
func (g *getRun) abort(err error) error {
	g.link.sendJSON(protocol.MsgBlobGetAbort, protocol.BlobGetAbort{ID: g.id, Error: err.Error()})
	return err
}

// awaitReady waits for the hub's answer to the download and returns the blob's size and
// wire encoding.
func (g *getRun) awaitReady(ctx context.Context) (int64, protocol.TransferEncoding, error) {
	select {
	case r := <-g.at.ready:
		if r.Error != "" {
			return 0, "", &blobRefused{msg: r.Error}
		}
		enc := r.Encoding
		if enc == "" {
			enc = protocol.TransferEncodingNone
		}
		return r.Size, enc, nil
	case <-g.link.done:
		return 0, "", errBlobLinkGone
	case <-g.stall.C:
		return 0, "", g.abort(errors.New("the hub did not answer the download"))
	case <-ctx.Done():
		return 0, "", g.abort(ctx.Err())
	}
}

// write writes the next data frame into the decoder pipe and acks it.
func (g *getRun) write(fr dataFrame) error {
	if fr.seq != g.seq+1 {
		return fmt.Errorf("data frame %d arrived after frame %d", fr.seq, g.seq)
	}
	if _, err := g.pw.Write(fr.data); err != nil {
		return err
	}
	g.seq, g.got = fr.seq, g.got+int64(len(fr.data))
	if !g.link.sendJSON(protocol.MsgBlobGetAck, protocol.BlobGetAck{ID: g.id, Seq: g.seq}) {
		return errBlobLinkGone
	}
	return nil
}

// finish takes the frames queued before the hub's done, closes the decoder pipe, checks
// the decoded bytes against size and dg, and makes the partial file private, synced and
// closed.
func (g *getRun) finish(dn protocol.BlobGetDone, size int64, dg blob.Digest) error {
	// Frames sent before done were queued before it: take them first.
	for drained := false; !drained; {
		select {
		case fr := <-g.at.data:
			if err := g.write(fr); err != nil {
				return g.abort(err)
			}
		default:
			drained = true
		}
	}
	if dn.Error != "" {
		return &blobRefused{msg: dn.Error}
	}
	if dn.Chunks != g.seq || dn.Bytes != g.got {
		return fmt.Errorf("received %d frames of %d bytes; the hub sent %d of %d", g.seq, g.got, dn.Chunks, dn.Bytes)
	}
	_ = g.pw.Close()
	decoded, cerr := g.copied()
	if cerr != nil {
		return cerr
	}
	g.decoded = decoded
	if decoded != size {
		return fmt.Errorf("decoded %d bytes; the blob is %d", decoded, size)
	}
	if g.h.Digest() != dg {
		return fmt.Errorf("the bytes received do not match %s", dg)
	}
	if err := g.f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	if err := g.f.Sync(); err != nil {
		return err
	}
	return g.f.Close()
}
