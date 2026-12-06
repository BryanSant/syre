package deploy

import (
	"context"
	"slices"

	"github.com/BryanSant/syre/internal/protocol"
)

// Retention bounds the domain's history (docs/design/factory.md, "Retention of releases,
// deploys and incidents"). What is live is always kept: each project's latest release,
// each environment's current and previous release and the deploys that say so (its
// latest success, and the latest success of the release before), every deploy that has
// not ended and the releases it applies and returns to. Beyond that each project keeps
// its last Releases releases and each environment its last Deploys deploys; the rest go,
// a release with its deploys and a deploy with its targets. Decisions on deploys
// (Decision) are kept: they are the decision timing's record, a few rows a week.
type Retention struct {
	Releases int
	Deploys  int
}

// DefaultRetention is the policy the hub runs.
var DefaultRetention = Retention{Releases: 20, Deploys: 50}

// Compacted is what one retention batch deleted.
type Compacted struct {
	Rows  int64
	Items int
	// Done: nothing is left to delete.
	Done bool
}

// Compact runs one bounded retention batch: at most limit deploys and limit releases.
func (s *Service) Compact(ctx context.Context, r Retention, limit int) (Compacted, error) {
	if limit <= 0 {
		limit = 500
	}
	keepRel, err := s.liveReleases(ctx)
	if err != nil {
		return Compacted{}, err
	}
	keepDep := map[string]bool{}
	envs, err := s.store.ListEnvironments(ctx, "")
	if err != nil {
		return Compacted{}, err
	}
	var dropDep []string
	for _, e := range envs {
		ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID}) // newest first
		if err != nil {
			return Compacted{}, err
		}
		ran := map[string]bool{} // the current release's latest success, then the one before
		for i, d := range ds {
			keep := i < r.Deploys || !d.State.Final()
			if d.State == protocol.DeploySucceeded && len(ran) < 2 && !ran[d.ReleaseID] {
				ran[d.ReleaseID], keep = true, true
			}
			if keep {
				// The deploy's release stays with it (a release goes with its deploys); the
				// release it replaced is the environment's previous one, kept as live, or
				// history that may go (its view then names no "from").
				keepDep[d.ID] = true
				keepRel[d.ReleaseID] = true
				continue
			}
			dropDep = append(dropDep, d.ID)
		}
	}
	// Deploys of environments deleted since are gone with them; a release's deploys in a
	// live environment are kept above, so its release is too.
	rels, err := s.store.ListReleases(ctx, "", 0) // newest first
	if err != nil {
		return Compacted{}, err
	}
	seen := map[string]int{}
	var dropRel []string
	for _, rel := range rels {
		seen[rel.ProjectID]++
		if seen[rel.ProjectID] <= r.Releases || keepRel[rel.ID] {
			continue
		}
		dropRel = append(dropRel, rel.ID)
	}
	var out Compacted
	out.Done = len(dropDep) <= limit && len(dropRel) <= limit
	dropDep, dropRel = dropDep[:min(len(dropDep), limit)], dropRel[:min(len(dropRel), limit)]
	n, err := s.store.DeleteDeploys(ctx, dropDep)
	out.Rows += int64(n)
	if err != nil {
		return out, err
	}
	m, err := s.store.DeleteReleases(ctx, dropRel)
	out.Rows += int64(m)
	out.Items = len(dropDep) + len(dropRel)
	if out.Items > 0 {
		s.logger.Info("deploy retention", "deploys", len(dropDep), "releases", len(dropRel))
	}
	return out, err
}

// liveReleases are the releases nothing may delete: every project's latest release, each
// environment's current and previous release, and the releases of deploys that have not
// ended (and what they return to).
func (s *Service) liveReleases(ctx context.Context) (map[string]bool, error) {
	live := map[string]bool{}
	rels, err := s.store.ListReleases(ctx, "", 0)
	if err != nil {
		return nil, err
	}
	latest := map[string]bool{}
	for _, r := range rels { // newest first
		if !latest[r.ProjectID] {
			latest[r.ProjectID] = true
			live[r.ID] = true
		}
	}
	envs, err := s.store.ListEnvironments(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		ds, err := s.store.ListDeploys(ctx, DeployFilter{EnvironmentID: e.ID, States: []protocol.DeployState{protocol.DeploySucceeded}, Limit: 50})
		if err != nil {
			return nil, err
		}
		ran := map[string]bool{} // the current release, then the one before it
		for _, d := range ds {
			if len(ran) == 2 {
				break
			}
			ran[d.ReleaseID] = true
			live[d.ReleaseID] = true
		}
	}
	open, err := s.store.ListDeploys(ctx, DeployFilter{States: slices.DeleteFunc(slices.Clone(protocol.DeployStates), protocol.DeployState.Final)})
	if err != nil {
		return nil, err
	}
	for _, d := range open {
		live[d.ReleaseID] = true
		if d.PreviousReleaseID != "" {
			live[d.PreviousReleaseID] = true
		}
	}
	return live, nil
}
