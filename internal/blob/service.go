package blob

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
)

// The blob domain (docs/design/modules.md): the hub's Store, the uploads machines make
// into it over their links (uploads.go), the REST handler (blobhttp), and deleting the
// blobs nothing names any more. What a blob is for is other domains' business: they
// name blobs by digest in their own tables and say which they still need through
// Referrer.

// Referrer names blobs something still needs: the marks of the collector's mark and
// sweep (Collect). The pipeline domain names its artifacts' blobs; through Pins, the
// deploy domain the digests a live release pins, the git host its mirrors' pending
// bundles, and the registry every layer, config and manifest it still records.
type Referrer interface {
	ReferencedDigests(ctx context.Context) ([]Digest, error)
}

// Pins is a list of Referrers that may grow after it is handed out (F3 adds its
// releases in the composition root). It is a Referrer itself: the union of their
// digests; any error fails it.
type Pins struct {
	mu   sync.Mutex
	list []namedReferrer
}

type namedReferrer struct {
	name string
	r    Referrer
}

// Add registers r under name (named in errors).
func (p *Pins) Add(name string, r Referrer) {
	p.mu.Lock()
	p.list = append(p.list, namedReferrer{name: name, r: r})
	p.mu.Unlock()
}

// ReferencedDigests is every digest the registered Referrers name, once each.
func (p *Pins) ReferencedDigests(ctx context.Context) ([]Digest, error) {
	p.mu.Lock()
	list := slices.Clone(p.list)
	p.mu.Unlock()
	var out []Digest
	for _, n := range list {
		d, err := n.r.ReferencedDigests(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n.name, err)
		}
		out = append(out, d...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// UploadScope says whether a machine may upload blobs for scope (a pipeline run's id, a
// snapshot pull's): an upload over a link is accepted only for that machine's work.
type UploadScope interface {
	AcceptsUpload(ctx context.Context, machine, scope string) bool
}

// Grace is how long the collector leaves a blob nothing names: an upload whose run
// result has not been recorded yet (the link dropped between the two), a registry push
// whose manifest has not arrived.
const Grace = 24 * time.Hour

// Deps is what a Service is built from.
type Deps struct {
	// Store is the hub's blob store (nil: the hub has none; uploads and REST refuse).
	Store Store
	// MaxSize is the largest blob accepted (0: no limit).
	MaxSize int64
	// Fleet carries uploads and downloads over machine links; Scope admits uploads and
	// Downloads admits downloads.
	Fleet     fleet.Dispatcher
	Scope     UploadScope
	Downloads DownloadScope
	// Referrers name the blobs the collector keeps.
	Referrers []Referrer
	// Background runs the work an upload or a download does off the link's read loop
	// (the store writing a blob, checking it when the upload ends, a download's
	// streaming) on the hub's lifetime: the hub's shutdown cancels it and waits for it.
	Background Background
	Logger     *slog.Logger
	// Now is the clock of Keep (nil: time.Now).
	Now func() time.Time
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the blob domain's contract.
type Service struct {
	store     Store
	max       int64
	fleet     fleet.Dispatcher
	scope     UploadScope
	downloads DownloadScope
	referrers []Referrer
	bg        Background
	logger    *slog.Logger
	now       func() time.Time
	// idle ends an upload no chunk or close arrived for in this long (uploadIdle).
	idle time.Duration

	mu      sync.Mutex
	uploads map[string]*upload // upload id
	gets    map[string]*download
	// recent are digests a domain was just told are stored, or is about to name (Keep):
	// the collector leaves them for Grace. The check and the delete happen under mu, so
	// a Keep either comes first (the blob stays) or finds the blob gone (and its caller
	// stores it again).
	recent map[Digest]time.Time
	pruned time.Time // when recent last lost its old entries
	// last is the collector's last run.
	last *Collection
}

// New builds the Service and attaches it to d.Fleet: it handles blob.put,
// blob.put.close, blob.put.abort and blob chunk frames (uploads), blob.get, blob.get.ack
// and blob.get.abort (downloads), and ends a link's uploads and downloads when the link
// ends.
func New(d Deps) *Service {
	s := &Service{store: d.Store, max: d.MaxSize, fleet: d.Fleet, scope: d.Scope, downloads: d.Downloads, referrers: d.Referrers,
		bg: d.Background, logger: cmp.Or(d.Logger, slog.Default()), now: d.Now,
		idle: uploadIdle, uploads: map[string]*upload{}, gets: map[string]*download{}, recent: map[Digest]time.Time{}}
	if s.now == nil {
		s.now = time.Now
	}
	if d.Fleet != nil {
		d.Fleet.Handle(protocol.MsgBlobPut, s.onPut)
		d.Fleet.Handle(protocol.MsgBlobPutClose, s.onPutClose)
		d.Fleet.Handle(protocol.MsgBlobPutAbort, s.onPutAbort)
		d.Fleet.HandleFrame(protocol.FrameBlobChunk, s.onChunk)
		d.Fleet.Handle(protocol.MsgBlobGet, s.onGet)
		d.Fleet.Handle(protocol.MsgBlobGetAck, s.onGetAck)
		d.Fleet.Handle(protocol.MsgBlobGetAbort, s.onGetAbort)
		d.Fleet.Watch("", fleet.Watcher{Unlinked: s.abortLink})
	}
	return s
}

// Store returns the hub's blob store (nil when it has none).
func (s *Service) Store() Store { return s.store }

// MaxSize is the largest blob accepted (0: no limit).
func (s *Service) MaxSize() int64 { return s.max }

// Keep records that a machine or client was just told d is stored, or that a domain is
// about to name it (a registry manifest naming a layer): the collector leaves it for
// Grace. Call it before checking the blob is there.
func (s *Service) Keep(d Digest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.recent[d] = now
	if now.Sub(s.pruned) > time.Minute {
		s.pruned = now
		for k, at := range s.recent {
			if now.Sub(at) > Grace {
				delete(s.recent, k)
			}
		}
	}
}

// Stats is the blob store's size, shown in Settings → Storage.
type Stats struct {
	// Available: the hub has a blob store.
	Available bool `json:"available"`
	// Backend is where the blobs are kept (disk, s3, gcs); Location names the place (the
	// directory, or s3://bucket/prefix/, gs://bucket/prefix/); Dir is the disk store's
	// directory.
	Backend  string `json:"backend,omitempty"`
	Location string `json:"location,omitempty"`
	Dir      string `json:"dir,omitempty"`
	// Error says why the counts are short (the store could not be listed).
	Error string `json:"error,omitempty"`
	Blobs int64  `json:"blobs"`
	Bytes int64  `json:"bytes"`
	// MaxBlobBytes is the largest blob the hub accepts.
	MaxBlobBytes int64     `json:"max_blob_bytes"`
	MeasuredAt   time.Time `json:"measured_at"`
}

// Stats walks the blob store.
func (s *Service) Stats(ctx context.Context) Stats {
	out := Stats{MaxBlobBytes: s.max, MeasuredAt: time.Now().UTC()}
	if s.store == nil {
		return out
	}
	out.Available = true
	switch st := s.store.(type) {
	case *Disk:
		out.Backend, out.Location, out.Dir = "disk", st.Location(), st.Dir()
	case *Object:
		out.Backend, out.Location = string(st.Kind()), st.Location()
	}
	if err := s.store.Walk(ctx, func(i Info) error {
		out.Blobs++
		out.Bytes += i.Size
		return nil
	}); err != nil {
		// The counts so far are shown with why they are short.
		out.Error = err.Error()
		s.logger.Warn("blob store: counting blobs stopped early", "err", err)
	}
	return out
}

// ErrReferrersUnavailable: a Referrer failed, so the collector deleted nothing.
var ErrReferrersUnavailable = errors.New("the blobs other domains need are unknown")

// Collection is one run of the collector.
type Collection struct {
	At time.Time `json:"at"`
	// Marked is how many digests the Referrers named.
	Marked int `json:"marked"`
	// Swept and FreedBytes are the blobs deleted and their size.
	Swept      int64   `json:"swept"`
	FreedBytes int64   `json:"freed_bytes"`
	DurationMS float64 `json:"duration_ms"`
	Error      string  `json:"error,omitempty"`
}

// LastCollection is the collector's last run (nil: none since the hub started).
func (s *Service) LastCollection() *Collection {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	c := *s.last
	return &c
}

// Collect is the blob store's garbage collector, the one path that deletes blobs: mark
// every digest a Referrer names (a Referrer that fails stops the run: nothing is
// deleted), then sweep every blob that is not marked, is older than Grace as of now
// and was not kept (Keep) within it.
func (s *Service) Collect(ctx context.Context, now time.Time) (Collection, error) {
	begin := time.Now()
	c, err := s.collect(ctx, now)
	c.At, c.DurationMS = now.UTC(), float64(time.Since(begin).Microseconds())/1000
	if err != nil {
		c.Error = err.Error()
	}
	if s.store != nil {
		s.mu.Lock()
		s.last = &c
		s.mu.Unlock()
	}
	return c, err
}

func (s *Service) collect(ctx context.Context, now time.Time) (Collection, error) {
	var c Collection
	if s.store == nil {
		return c, nil
	}
	marked := map[Digest]bool{}
	for _, r := range s.referrers {
		ds, err := r.ReferencedDigests(ctx)
		if err != nil {
			return c, fmt.Errorf("%w: %w", ErrReferrersUnavailable, err)
		}
		for _, d := range ds {
			marked[d] = true
		}
	}
	c.Marked = len(marked)
	cutoff := now.Add(-Grace)
	var victims []Info
	if err := s.store.Walk(ctx, func(i Info) error {
		if !marked[i.Digest] && i.ModTime.Before(cutoff) {
			victims = append(victims, i)
		}
		return nil
	}); err != nil {
		return c, err
	}
	for _, v := range victims {
		deleted, err := s.sweep(ctx, v.Digest)
		if err != nil {
			return c, err
		}
		if deleted {
			c.Swept++
			c.FreedBytes += v.Size
		}
	}
	// A bucket also keeps the parts of uploads a stopped hub never finished.
	if o, ok := s.store.(*Object); ok {
		if _, err := o.Sweep(ctx); err != nil {
			s.logger.Warn("blob store: abort unfinished uploads failed", "store", o.Location(), "err", err)
		}
	}
	return c, nil
}

// sweep deletes d unless it was kept within Grace; the check and the delete are one
// step under mu (see recent).
func (s *Service) sweep(ctx context.Context, d Digest) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.recent[d]; ok && s.now().Sub(at) <= Grace {
		return false, nil
	}
	if err := s.store.Delete(ctx, d); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
