package incident

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/deploy"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/protocol"
)

// Retention bounds the incidents kept (docs/design/factory.md, "Retention of releases,
// deploys and incidents"): every open incident is kept, and each project keeps its last
// Resolved resolved incidents (by when they resolved) with their timelines; older
// resolved ones go. A failure that comes back after its incident went opens a new one
// (and files a new issue): the old one is long past the loop guard's concern.
type Retention struct {
	Resolved int
}

// DefaultRetention is the policy the hub runs.
var DefaultRetention = Retention{Resolved: 50}

// Compact deletes at most limit resolved incidents beyond what r keeps; done reports
// that nothing is left to delete.
func (s *Service) Compact(ctx context.Context, r Retention, limit int) (deleted int, done bool, err error) {
	if limit <= 0 {
		limit = 500
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	resolved, err := s.store.List(ctx, Filter{States: []State{StateResolved}})
	if err != nil {
		return 0, false, err
	}
	// Newest resolved first, per project.
	slices.SortStableFunc(resolved, func(a, b Incident) int {
		return resolvedAt(b).Compare(resolvedAt(a))
	})
	kept := map[string]int{}
	var drop []string
	for _, inc := range resolved {
		kept[inc.ProjectID]++
		if kept[inc.ProjectID] > r.Resolved {
			drop = append(drop, inc.ID)
		}
	}
	done = len(drop) <= limit
	drop = drop[:min(len(drop), limit)]
	if len(drop) == 0 {
		return 0, done, nil
	}
	n, err := s.store.Delete(ctx, drop)
	if err == nil {
		s.logger.Info("incident retention", "incidents", n)
	}
	return n, done, err
}

// resolvedAt is when a resolved incident resolved.
func resolvedAt(i Incident) time.Time {
	if i.ResolvedAt != nil {
		return *i.ResolvedAt
	}
	return i.UpdatedAt
}

// OnDeployFinished resolves the open incidents of services an environment no longer
// runs: a deploy that succeeded brought a release without them (a service removed from
// the deploy file, or a rollback to a release that had none). Their checks stopped with
// the service, so they would never turn green; each issue gets a note saying why.
// Resolving twice resolves once.
func (s *Service) OnDeployFinished(ctx context.Context, _ events.Meta, ev deploy.DeployFinished) error {
	if ev.State != protocol.DeploySucceeded {
		return nil
	}
	rel, err := s.deploys.Release(ctx, ev.ReleaseID)
	if err != nil {
		s.logger.Warn("read a deployed release failed", "release_id", ev.ReleaseID, "err", err)
		return nil // the release is gone: nothing to compare with
	}
	runs := map[string]bool{}
	for _, sv := range rel.Services {
		runs[sv.Name] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	open, err := s.store.List(ctx, Filter{EnvironmentID: ev.EnvironmentID, States: []State{StateOpen}})
	if err != nil {
		return err
	}
	now := s.now().UTC()
	for _, inc := range open {
		if runs[inc.Service] {
			continue
		}
		why := fmt.Sprintf("service `%s` is no longer deployed to %s (release %s, deploy %s, does not have it), so its check stopped",
			inc.Service, ev.Environment, rel.SID, ev.DeploySID)
		if err := s.resolveWith(ctx, inc, now, "", "service removed: "+rel.SID+" does not run it", why); err != nil {
			return err
		}
	}
	return nil
}
