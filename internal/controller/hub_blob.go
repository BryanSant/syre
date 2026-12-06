package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/protocol"
)

// The hub's blob store (docs/design/factory.md, "Blobs and artifacts"; internal/blob)
// and the uploads machines make into it over their links (protocol/blob.go).
//
// syred puts a passing pipeline run's artifacts here before it reports the run passed,
// on whatever link it has: blob.put names the digest and size and the run it is for
// (an upload is accepted only for a run running on that machine), the hub answers
// whether it already has the blob, then writes each chunk frame into the store as it
// arrives (through a pipe into blob.Store.Put, which hashes as it writes) and acks it,
// and on blob.put.close answers blob.put.done once the bytes matched the digest and
// the blob is in place. A link that drops aborts its uploads; nothing partial is kept.

// blobUploadsPerLink bounds the uploads one machine link may have open at once.
const blobUploadsPerLink = 4

// blobAckTimeout bounds how long acking a chunk may wait for room on the link.
const blobAckTimeout = 10 * time.Second

// blobGrace is how long retention leaves a blob no artifact names: an upload whose run
// result has not been recorded yet (the link dropped between the two).
const blobGrace = 24 * time.Hour

// BlobRefs lists digests something besides artifact rows still needs; retention keeps
// those blobs and the artifacts that name them. F3 registers the digests its live
// releases pin (AddBlobRefs). An error stops retention from deleting any artifact or
// blob in that pass.
type BlobRefs func(ctx context.Context) ([]string, error)

// hubBlobs is the hub's blob state.
type hubBlobs struct {
	mu      sync.Mutex
	store   blob.Store
	max     int64
	uploads map[string]*blobUpload // upload id
	// recent are digests confirmed to machines (stored or already there) recently:
	// retention leaves them while their run's result may still be on its way.
	recent map[blob.Digest]time.Time
	refs   []namedBlobRefs
}

type namedBlobRefs struct {
	name string
	fn   BlobRefs
}

type blobUpload struct {
	id     string
	wc     *workerConn
	digest blob.Digest
	size   int64
	pw     *io.PipeWriter
	result chan error // the store's Put outcome, once
	seq    uint64
	bytes  int64
	// stored: the store already finished (another upload of the digest won); further
	// chunks are acknowledged and dropped.
	stored bool
}

// SetBlobStore makes st the hub's blob store; uploads larger than maxBytes are refused
// (0: no limit).
func (h *Hub) SetBlobStore(st blob.Store, maxBytes int64) {
	h.blobs.mu.Lock()
	h.blobs.store, h.blobs.max = st, maxBytes
	h.blobs.mu.Unlock()
}

// BlobStore returns the hub's blob store (nil when it has none).
func (h *Hub) BlobStore() blob.Store {
	h.blobs.mu.Lock()
	defer h.blobs.mu.Unlock()
	return h.blobs.store
}

func (h *Hub) blobMax() int64 {
	h.blobs.mu.Lock()
	defer h.blobs.mu.Unlock()
	return h.blobs.max
}

// AddBlobRefs registers a provider of digests retention must keep (see BlobRefs).
func (h *Hub) AddBlobRefs(name string, fn BlobRefs) {
	h.blobs.mu.Lock()
	h.blobs.refs = append(h.blobs.refs, namedBlobRefs{name: name, fn: fn})
	h.blobs.mu.Unlock()
}

// blobRefDigests is every digest the registered providers name.
func (h *Hub) blobRefDigests(ctx context.Context) ([]string, error) {
	h.blobs.mu.Lock()
	refs := slices.Clone(h.blobs.refs)
	h.blobs.mu.Unlock()
	var out []string
	for _, r := range refs {
		d, err := r.fn(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.name, err)
		}
		out = append(out, d...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// noteBlob records that a machine was told d is stored.
func (h *Hub) noteBlob(d blob.Digest) {
	h.blobs.mu.Lock()
	if h.blobs.recent == nil {
		h.blobs.recent = map[blob.Digest]time.Time{}
	}
	now := time.Now()
	h.blobs.recent[d] = now
	for k, at := range h.blobs.recent {
		if now.Sub(at) > blobGrace {
			delete(h.blobs.recent, k)
		}
	}
	h.blobs.mu.Unlock()
}

// recentBlob reports whether d was confirmed to a machine within blobGrace.
func (h *Hub) recentBlob(d blob.Digest) bool {
	h.blobs.mu.Lock()
	defer h.blobs.mu.Unlock()
	at, ok := h.blobs.recent[d]
	return ok && time.Since(at) <= blobGrace
}

// handleBlobMessage handles the blob upload messages; it reports whether env was one.
func (h *Hub) handleBlobMessage(ctx context.Context, wc *workerConn, env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgBlobPut:
		p, err := protocol.DecodePayload[protocol.BlobPut](env)
		if err == nil {
			h.onBlobPut(ctx, wc, p)
		}
	case protocol.MsgBlobPutClose:
		p, err := protocol.DecodePayload[protocol.BlobPutClose](env)
		if err == nil {
			h.onBlobPutClose(wc, p)
		}
	case protocol.MsgBlobPutAbort:
		p, err := protocol.DecodePayload[protocol.BlobPutAbort](env)
		if err == nil {
			if u := h.takeUpload(wc, p.ID); u != nil {
				u.pw.CloseWithError(errors.New("the machine aborted the upload: " + p.Error))
			}
		}
	default:
		return false
	}
	return true
}

// onBlobPut opens an upload, or answers that the blob is there already or why not.
func (h *Hub) onBlobPut(ctx context.Context, wc *workerConn, p protocol.BlobPut) {
	answer := func(r protocol.BlobPutReady) {
		r.ID = p.ID
		_ = h.sendWorkerJSONCtx(ctx, wc, protocol.MsgBlobPutReady, r)
	}
	refuse := func(format string, args ...any) { answer(protocol.BlobPutReady{Error: fmt.Sprintf(format, args...)}) }
	st := h.BlobStore()
	switch {
	case st == nil:
		refuse("this hub has no blob store")
		return
	case len(p.ID) != protocol.FrameTaskIDSize:
		refuse("an upload id is %d characters", protocol.FrameTaskIDSize)
		return
	}
	dg, err := blob.ParseDigest(p.Digest)
	if err != nil {
		refuse("%v", err)
		return
	}
	if _, ok := h.pipelineRunOn(ctx, wc, p.RunID); !ok {
		refuse("pipeline run %s is not running on this machine", p.RunID)
		return
	}
	if max := h.blobMax(); p.Size < 0 || max > 0 && p.Size > max {
		refuse("the blob is %d bytes; this hub accepts at most %d", p.Size, max)
		return
	}
	if _, err := st.Stat(ctx, dg); err == nil {
		h.noteBlob(dg)
		answer(protocol.BlobPutReady{Have: true})
		return
	}
	pr, pw := io.Pipe()
	u := &blobUpload{id: p.ID, wc: wc, digest: dg, size: p.Size, pw: pw, result: make(chan error, 1)}
	h.blobs.mu.Lock()
	if h.blobs.uploads == nil {
		h.blobs.uploads = map[string]*blobUpload{}
	}
	open := 0
	for _, o := range h.blobs.uploads {
		if o.wc == wc {
			open++
		}
	}
	_, dup := h.blobs.uploads[p.ID]
	if !dup && open < blobUploadsPerLink {
		h.blobs.uploads[p.ID] = u
	}
	h.blobs.mu.Unlock()
	switch {
	case dup:
		refuse("upload %s is already open", p.ID)
		return
	case open >= blobUploadsPerLink:
		refuse("this machine already has %d uploads open", open)
		return
	}
	go func() {
		_, err := st.Put(h.ctx, dg, p.Size, pr)
		if err == nil {
			err = errPutEnded
		}
		pr.CloseWithError(err)
		if errors.Is(err, errPutEnded) {
			err = nil
		}
		u.result <- err
	}()
	answer(protocol.BlobPutReady{})
}

// errPutEnded closes an upload's pipe once the store finished reading it.
var errPutEnded = errors.New("the blob is stored")

// onBlobChunk writes one chunk of an open upload into the store and acks it.
func (h *Hub) onBlobChunk(ctx context.Context, wc *workerConn, raw []byte) {
	id, seq, data, err := protocol.DecodeBlobChunk(raw)
	if err != nil {
		return
	}
	h.blobs.mu.Lock()
	u := h.blobs.uploads[id]
	h.blobs.mu.Unlock()
	if u == nil || u.wc != wc {
		return
	}
	if seq != u.seq+1 {
		h.failUpload(ctx, u, fmt.Sprintf("chunk %d arrived after chunk %d", seq, u.seq))
		return
	}
	u.seq, u.bytes = seq, u.bytes+int64(len(data))
	if !u.stored {
		if _, err := u.pw.Write(data); err != nil {
			// The store stopped reading: it has the blob already, or it failed.
			if perr := <-u.result; perr != nil {
				h.failUpload(ctx, u, perr.Error())
				return
			}
			u.stored = true
		}
	}
	actx, cancel := context.WithTimeout(ctx, blobAckTimeout)
	defer cancel()
	if h.sendWorkerJSONCtx(actx, wc, protocol.MsgBlobPutAck, protocol.BlobPutAck{ID: id, Seq: seq}) != nil {
		h.failUpload(ctx, u, "the machine's link is not taking acks")
	}
}

// onBlobPutClose finishes an upload: the store checks the bytes against the digest and
// the machine is told the outcome.
func (h *Hub) onBlobPutClose(wc *workerConn, p protocol.BlobPutClose) {
	u := h.takeUpload(wc, p.ID)
	if u == nil {
		return
	}
	if p.Chunks != u.seq || p.Bytes != u.bytes {
		why := fmt.Sprintf("the hub received %d chunks of %d bytes, not %d of %d", u.seq, u.bytes, p.Chunks, p.Bytes)
		u.pw.CloseWithError(errors.New(why))
		h.answerUpload(wc, protocol.BlobPutDone{ID: u.id, Error: why})
		return
	}
	// The store checks the digest and fsyncs: off the link's read loop.
	go func() {
		var err error
		if !u.stored {
			_ = u.pw.Close()
			err = <-u.result
		}
		done := protocol.BlobPutDone{ID: u.id, OK: err == nil}
		if err != nil {
			done.Error = err.Error()
			h.logger.Warn("blob upload failed", "worker_id", wc.id, "digest", u.digest, "err", err)
		} else {
			h.noteBlob(u.digest)
		}
		h.answerUpload(wc, done)
	}()
}

// answerUpload tells the machine how an upload ended, waiting a while for room on its
// link (a lost answer would leave syred waiting for it).
func (h *Hub) answerUpload(wc *workerConn, done protocol.BlobPutDone) {
	ctx, cancel := context.WithTimeout(h.ctx, blobAckTimeout)
	defer cancel()
	_ = h.sendWorkerJSONCtx(ctx, wc, protocol.MsgBlobPutDone, done)
}

// failUpload ends an upload with an error the machine is told.
func (h *Hub) failUpload(ctx context.Context, u *blobUpload, why string) {
	if h.takeUpload(u.wc, u.id) == nil {
		return
	}
	u.pw.CloseWithError(errors.New(why))
	_ = h.sendWorkerJSONCtx(ctx, u.wc, protocol.MsgBlobPutDone, protocol.BlobPutDone{ID: u.id, Error: why})
}

// takeUpload removes and returns wc's upload id (nil when it has none).
func (h *Hub) takeUpload(wc *workerConn, id string) *blobUpload {
	h.blobs.mu.Lock()
	defer h.blobs.mu.Unlock()
	u := h.blobs.uploads[id]
	if u == nil || u.wc != wc {
		return nil
	}
	delete(h.blobs.uploads, id)
	return u
}

// abortBlobUploads drops the uploads of a link that ended.
func (h *Hub) abortBlobUploads(wc *workerConn) {
	h.blobs.mu.Lock()
	var gone []*blobUpload
	for id, u := range h.blobs.uploads {
		if u.wc == wc {
			gone = append(gone, u)
			delete(h.blobs.uploads, id)
		}
	}
	h.blobs.mu.Unlock()
	for _, u := range gone {
		u.pw.CloseWithError(errors.New("the machine's link ended"))
	}
}

// BlobStoreStats is the blob store's size, shown in Settings → Storage.
type BlobStoreStats struct {
	// Available: the hub has a blob store.
	Available bool   `json:"available"`
	Dir       string `json:"dir,omitempty"`
	Blobs     int64  `json:"blobs"`
	Bytes     int64  `json:"bytes"`
	// MaxBlobBytes is the largest blob the hub accepts.
	MaxBlobBytes int64     `json:"max_blob_bytes"`
	MeasuredAt   time.Time `json:"measured_at"`
}

// measureBlobs walks the blob store.
func (h *Hub) measureBlobs(ctx context.Context) BlobStoreStats {
	st := h.BlobStore()
	out := BlobStoreStats{MaxBlobBytes: h.blobMax(), MeasuredAt: time.Now().UTC()}
	if st == nil {
		return out
	}
	out.Available = true
	if d, ok := st.(*blob.Disk); ok {
		out.Dir = d.Dir()
	}
	_ = st.Walk(ctx, func(i blob.Info) error {
		out.Blobs++
		out.Bytes += i.Size
		return nil
	})
	return out
}

// sweepBlobs deletes the blobs no artifact names and no BlobRefs provider keeps, once
// they are older than blobGrace and were not confirmed to a machine within it. It
// returns how many it deleted and their bytes.
func (h *Hub) sweepBlobs(ctx context.Context, keep []string) (int64, int64, error) {
	st := h.BlobStore()
	if st == nil {
		return 0, 0, nil
	}
	named, err := h.store.ArtifactDigests(ctx)
	if err != nil {
		return 0, 0, err
	}
	referenced := make(map[blob.Digest]bool, len(named)+len(keep))
	for _, d := range append(named, keep...) {
		referenced[blob.Digest(d)] = true
	}
	cutoff := h.retentionNow().Add(-blobGrace)
	var victims []blob.Info
	if err := st.Walk(ctx, func(i blob.Info) error {
		if !referenced[i.Digest] && i.ModTime.Before(cutoff) && !h.recentBlob(i.Digest) {
			victims = append(victims, i)
		}
		return nil
	}); err != nil {
		return 0, 0, err
	}
	var n, bytes int64
	for _, v := range victims {
		if h.recentBlob(v.Digest) {
			continue // a machine was just told it is there
		}
		if err := st.Delete(ctx, v.Digest); err != nil && !errors.Is(err, blob.ErrNotFound) {
			return n, bytes, err
		}
		n++
		bytes += v.Size
	}
	return n, bytes, nil
}
