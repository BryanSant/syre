package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Retention is how long runs and their artifacts are kept (Settings → Storage). Each
// repo keeps its last KeepPassed passed runs with their artifacts, whatever their age;
// other artifacts go as soon as their run is not among those (unless another domain
// still needs the digest: Deps.Keep); other ended runs are deleted with their steps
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
	return s.store.Compact(ctx, now, r, keep, limit)
}
