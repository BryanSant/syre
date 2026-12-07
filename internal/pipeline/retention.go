package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Retention is how long runs and their artifacts and images are kept (Settings →
// Storage). Each repo keeps its last KeepPassed passed runs with their artifacts and
// images, whatever their age; other artifacts and images go as soon as their run is not
// among those (unless another domain still needs the digest: Deps.Keep), an image with
// its tag in the registry; other ended runs are deleted with their steps
// EndedFor after they ended. Queued and running runs are never touched. Blobs are the
// blob domain's: it deletes the ones nothing names any more.
type Retention struct {
	KeepPassed int
	EndedFor   time.Duration
}

// DefaultRetention is the policy unless the user changed it.
var DefaultRetention = Retention{KeepPassed: 10, EndedFor: 90 * 24 * time.Hour}

// Bounds of the retention settings: KeepPassed in runs, EndedFor in days.
const (
	MinKeepPassed   = 1
	MaxKeepPassed   = 1000
	MinEndedForDays = 7
	MaxEndedForDays = 3650
)

// ErrKeepUnavailable: the digests other domains need could not be read, so nothing is
// deleted this time.
var ErrKeepUnavailable = errors.New("the blobs other domains need are unknown")

// Compact runs one bounded retention batch of at most limit rows.
func (s *Service) Compact(ctx context.Context, now time.Time, r Retention, limit int) (Compacted, error) {
	var keep []string
	if s.keep != nil {
		ds, err := s.keep.ReferencedDigests(ctx)
		if err != nil {
			return Compacted{}, fmt.Errorf("%w: %w", ErrKeepUnavailable, err)
		}
		for _, d := range ds {
			keep = append(keep, string(d))
		}
	}
	res, err := s.store.Compact(ctx, now, r, keep, limit)
	if err != nil {
		return res, err
	}
	// The images that went leave the registry too (their tag; the registry forgets the
	// manifest a day later, and the blob collector its blobs). A tag a failure leaves is
	// a person's to delete (Projects and repos → Images).
	for _, im := range res.Images {
		if s.registry == nil {
			break
		}
		tag := im.SHA
		if err := s.registry.UntagImage(ctx, im.ProjectID, im.Name, tag, im.Digest); err != nil {
			s.logger.Warn("pipeline retention: deleting an old image's tag failed", "image", im.Reference, "err", err)
		}
	}
	return res, nil
}
