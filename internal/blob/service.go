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

// Referrer names blobs something still needs. The pipeline domain names its artifacts'
// blobs; F3's releases name the digests a live release pins.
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

// UploadScope says whether a machine may upload blobs for scope (a pipeline run's id):
// an upload over a link is accepted only for work running on that machine.
type UploadScope interface {
	AcceptsUpload(ctx context.Context, machine, scope string) bool
}

// Grace is how long the sweep leaves a blob nothing names: an upload whose run result
// has not been recorded yet (the link dropped between the two).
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
	// Referrers name the blobs the sweep keeps.
	Referrers []Referrer
	// Lifetime bounds background work (a blob still being written when an upload ends).
	Lifetime context.Context
	Logger   *slog.Logger
}

// Service is the blob domain's contract.
type Service struct {
	store     Store
	max       int64
	fleet     fleet.Dispatcher
	scope     UploadScope
	downloads DownloadScope
	referrers []Referrer
	lifetime  context.Context
	logger    *slog.Logger

	mu      sync.Mutex
	uploads map[string]*upload // upload id
	gets    map[string]*download
	// recent are digests confirmed to machines (stored or already there) recently: the
	// sweep leaves them while their run's result may still be on its way.
	recent map[Digest]time.Time
}

// New builds the Service and attaches it to d.Fleet: it handles blob.put,
// blob.put.close, blob.put.abort and blob chunk frames (uploads), blob.get, blob.get.ack
// and blob.get.abort (downloads), and ends a link's uploads and downloads when the link
// ends.
func New(d Deps) *Service {
	s := &Service{store: d.Store, max: d.MaxSize, fleet: d.Fleet, scope: d.Scope, downloads: d.Downloads, referrers: d.Referrers,
		lifetime: cmp.Or[context.Context](d.Lifetime, context.Background()), logger: cmp.Or(d.Logger, slog.Default()),
		uploads: map[string]*upload{}, gets: map[string]*download{}, recent: map[Digest]time.Time{}}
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

// Confirmed records that a machine or client was told d is stored: the sweep leaves it
// for Grace.
func (s *Service) Confirmed(d Digest) {
	s.mu.Lock()
	now := time.Now()
	s.recent[d] = now
	for k, at := range s.recent {
		if now.Sub(at) > Grace {
			delete(s.recent, k)
		}
	}
	s.mu.Unlock()
}

// recentlyConfirmed reports whether d was confirmed within Grace.
func (s *Service) recentlyConfirmed(d Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.recent[d]
	return ok && time.Since(at) <= Grace
}

// Stats is the blob store's size, shown in Settings → Storage.
type Stats struct {
	// Available: the hub has a blob store.
	Available bool   `json:"available"`
	Dir       string `json:"dir,omitempty"`
	Blobs     int64  `json:"blobs"`
	Bytes     int64  `json:"bytes"`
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
	if d, ok := s.store.(*Disk); ok {
		out.Dir = d.Dir()
	}
	_ = s.store.Walk(ctx, func(i Info) error {
		out.Blobs++
		out.Bytes += i.Size
		return nil
	})
	return out
}

// ErrReferrersUnavailable: a Referrer failed, so the sweep deleted nothing.
var ErrReferrersUnavailable = errors.New("the blobs other domains need are unknown")

// Sweep deletes the blobs no Referrer names, once they are older than Grace (as of now)
// and were not confirmed to a machine within it. It returns how many it deleted and
// their bytes.
func (s *Service) Sweep(ctx context.Context, now time.Time) (int64, int64, error) {
	if s.store == nil {
		return 0, 0, nil
	}
	referenced := map[Digest]bool{}
	for _, r := range s.referrers {
		ds, err := r.ReferencedDigests(ctx)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %w", ErrReferrersUnavailable, err)
		}
		for _, d := range ds {
			referenced[d] = true
		}
	}
	cutoff := now.Add(-Grace)
	var victims []Info
	if err := s.store.Walk(ctx, func(i Info) error {
		if !referenced[i.Digest] && i.ModTime.Before(cutoff) && !s.recentlyConfirmed(i.Digest) {
			victims = append(victims, i)
		}
		return nil
	}); err != nil {
		return 0, 0, err
	}
	var n, bytes int64
	for _, v := range victims {
		if s.recentlyConfirmed(v.Digest) {
			continue // a machine was just told it is there
		}
		if err := s.store.Delete(ctx, v.Digest); err != nil && !errors.Is(err, ErrNotFound) {
			return n, bytes, err
		}
		n++
		bytes += v.Size
	}
	return n, bytes, nil
}
