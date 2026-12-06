package blob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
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
// links and retrying refusals with backoff. dst exists only once its bytes matched the
// digest. It returns the blob's size.
func (d *Downloader) Download(ctx context.Context, scope, digest, dst string) (int64, error) {
	dg, err := blob.ParseDigest(digest)
	if err != nil {
		return 0, err
	}
	wait := d.RetryMin
	if wait <= 0 {
		wait = blobRetryMin
	}
	refusals := 0
	for {
		link, err := d.links.wait(ctx)
		if err != nil {
			return 0, err
		}
		n, err := d.get(ctx, link, scope, dg, dst)
		if err == nil {
			return n, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		// A dropped link waits for the next one; anything else (a refusal, bytes that do
		// not match) counts against the attempts.
		if !errors.Is(err, errBlobLinkGone) {
			if refusals++; refusals >= blobUploadAttempts {
				return 0, err
			}
		}
		d.logger.Info("blob download interrupted; retrying", "scope", scope, "digest", dg, "err", err, "in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		wait = min(2*wait, blobRetryMax)
	}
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
	abort := func(err error) error {
		link.sendJSON(protocol.MsgBlobGetAbort, protocol.BlobGetAbort{ID: id, Error: err.Error()})
		return err
	}
	if !link.sendJSON(protocol.MsgBlobGet, protocol.BlobGet{ID: id, Scope: scope, Digest: string(dg)}) {
		return 0, errBlobLinkGone
	}
	stall := time.NewTimer(blobStall)
	defer stall.Stop()
	var size int64
	select {
	case r := <-at.ready:
		if r.Error != "" {
			return 0, &blobRefused{msg: r.Error}
		}
		size = r.Size
	case <-link.done:
		return 0, errBlobLinkGone
	case <-stall.C:
		return 0, abort(errors.New("the hub did not answer the download"))
	case <-ctx.Done():
		return 0, abort(ctx.Err())
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, abort(err)
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".part-*")
	if err != nil {
		return 0, abort(err)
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
	h := blob.NewHasher()
	var seq uint64
	var got int64
	write := func(fr dataFrame) error {
		if fr.seq != seq+1 {
			return fmt.Errorf("data frame %d arrived after frame %d", fr.seq, seq)
		}
		if _, err := f.Write(fr.data); err != nil {
			return err
		}
		_, _ = h.Write(fr.data) // a hash never fails to take bytes
		seq, got = fr.seq, got+int64(len(fr.data))
		if !link.sendJSON(protocol.MsgBlobGetAck, protocol.BlobGetAck{ID: id, Seq: seq}) {
			return errBlobLinkGone
		}
		return nil
	}
	for {
		stall.Reset(blobStall)
		select {
		case fr := <-at.data:
			if err := write(fr); err != nil {
				return 0, abort(err)
			}
			continue
		case dn := <-at.done:
			// Frames sent before done were queued before it: take them first.
			for drained := false; !drained; {
				select {
				case fr := <-at.data:
					if err := write(fr); err != nil {
						return 0, abort(err)
					}
				default:
					drained = true
				}
			}
			if dn.Error != "" {
				return 0, &blobRefused{msg: dn.Error}
			}
			if dn.Chunks != seq || dn.Bytes != got || got != size {
				return 0, fmt.Errorf("received %d frames of %d bytes; the hub sent %d of %d (the blob is %d)", seq, got, dn.Chunks, dn.Bytes, size)
			}
			if h.Digest() != dg {
				return 0, fmt.Errorf("the bytes received do not match %s", dg)
			}
			if err := f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
				return 0, err
			}
			if err := f.Sync(); err != nil {
				return 0, err
			}
			if err := f.Close(); err != nil {
				return 0, err
			}
			if err := atomicfile.Replace(tmp, dst); err != nil {
				return 0, err
			}
			kept = true
			return got, nil
		case <-link.done:
			return 0, errBlobLinkGone
		case <-stall.C:
			return 0, abort(errors.New("the hub stopped sending the download"))
		case <-ctx.Done():
			return 0, abort(ctx.Err())
		}
	}
}
