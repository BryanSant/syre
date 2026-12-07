package provenance

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/events"
)

// Retention (docs/design/provenance.md, "Retention"): a repo's or a project's merges and
// hunks go with it; nothing else ever deletes them (the 30-day compaction does not touch
// the domain's tables, and the snapshots they were computed from may be reaped after).
// The domain's step in a compaction pass deletes nothing: it settles the merges still
// pending after FetchFor (their machine never came back) from what the hub has.

// OnRepoDeleted forgets a deleted repo's merges (subscriber provenance.forget-deleted-repo).
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	_, err := s.store.DeleteRepo(ctx, ev.RepoID)
	return err
}

// OnProjectDeleted forgets a deleted project's merges (subscriber
// provenance.forget-deleted-project).
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	_, err := s.store.DeleteProject(ctx, ev.ProjectID)
	return err
}

// Settled is what one Compact batch did.
type Settled struct {
	Rows int64
	Done bool
}

// Compact records up to limit merges pending since before now-FetchFor with what the hub
// has (no fetch from the machine): the domain's retention step.
func (s *Service) Compact(ctx context.Context, now time.Time, limit int) (Settled, error) {
	pending, err := s.store.Pending(ctx, "", now.Add(-s.cfg.FetchFor))
	if err != nil {
		return Settled{}, err
	}
	var out Settled
	for i, m := range pending {
		if i == limit {
			return out, nil
		}
		if err := s.process(ctx, m.ID, true); err != nil {
			s.logger.Warn("settle a pending merge's provenance failed", "merge", m.ID, "err", err)
			if ferr := s.store.Fail(ctx, m.ID, err.Error()); ferr != nil {
				return out, ferr
			}
		}
		out.Rows++
	}
	out.Done = true
	return out, nil
}
