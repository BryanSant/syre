package snapshot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Fetching commits that are not turns' snapshots (a delivered merge, for the provenance
// domain) through the same pull path: the machine names them under the pull's fetch
// prefix, bundles them without what the shadow repo has, and the hub points the refs the
// caller asked for at them.

// CommitFetch asks for commits of a repo in its shadow repo, from the checkout the work's
// chats last worked in.
type CommitFetch struct {
	RepoID string
	// Chats are the chats whose work holds the commits: the latest turn snapshot of the
	// repo among them names the machine and its checkout. None: only what the shadow repo
	// has.
	Chats []string
	// Branch is fetched from the checkout's remote when a commit is missing there.
	Branch  string
	Commits []string
	// Have are commits the shadow repo has, besides its recent turn tips (the bundle
	// leaves out what they reach).
	Have []string
	// Pins are refs under refs/syre/ to point once the commits are in (ref -> commit):
	// what keeps them from the shadow repo's gc.
	Pins map[string]string
}

// fetchTimeout bounds a commit fetch's wait for the machine.
const fetchTimeout = 2 * time.Minute

// fetchOp is a commit fetch waiting for its machine's answer.
type fetchOp struct {
	machine string
	digest  string
	done    chan protocol.SnapshotPushed
}

// FetchCommits brings f's commits into the repo's shadow repo and points f.Pins at them.
// A shadow repo that has them already only gets the pins. ErrConflict: the machine is not
// linked (ask again when it is); ErrNotFound: the machine no longer has them.
func (s *Service) FetchCommits(ctx context.Context, f CommitFetch) error {
	if s.shadows == nil {
		return fmt.Errorf("%w: this hub keeps no shadow repos", ErrConflict)
	}
	for _, c := range f.Commits {
		if !gitutil.ValidObjectName(c) {
			return fmt.Errorf("%w: commit %q", ErrInvalid, c)
		}
	}
	dir, err := s.shadows.Shadow(ctx, f.RepoID)
	if err != nil {
		return err
	}
	have, err := gitutil.HaveObjects(ctx, dir, f.Commits)
	if err != nil {
		return err
	}
	if len(have) < len(f.Commits) {
		if err := s.fetchFromMachine(ctx, dir, f); err != nil {
			return err
		}
	}
	unlock := s.lock("shadow:" + f.RepoID)
	defer unlock()
	return gitutil.SetSnapshotRefs(ctx, dir, f.Pins)
}

// fetchFromMachine asks f's machine for a bundle of f's commits and fetches it into dir.
func (s *Service) fetchFromMachine(ctx context.Context, dir string, f CommitFetch) error {
	if !s.stores() {
		return fmt.Errorf("%w: this hub cannot pull from machines", ErrConflict)
	}
	src, err := s.latestRow(ctx, f.RepoID, f.Chats)
	if err != nil {
		return err
	}
	tips, err := gitutil.RecentTurnTips(ctx, dir, 30)
	if err != nil {
		return err
	}
	have, err := gitutil.HaveObjects(ctx, dir, nonEmpty(append(slices.Clone(f.Have), tips...)...))
	if err != nil {
		return err
	}
	op := &fetchOp{machine: src.MachineID, done: make(chan protocol.SnapshotPushed, 1)}
	pullID := ids.UUID()
	s.mu.Lock()
	s.fetches[pullID] = op
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.fetches, pullID)
		s.mu.Unlock()
	}()
	msg := protocol.SnapshotPull{PullID: pullID, Checkout: src.Checkout, Refs: []string{}, Have: have, Commits: f.Commits, Branch: f.Branch}
	switch err := s.fleet.Send(src.MachineID, protocol.MsgSnapshotPull, msg); {
	case errors.Is(err, fleet.ErrNoLink), errors.Is(err, fleet.ErrBusy):
		return fmt.Errorf("%w: machine %s is not linked", ErrConflict, src.MachineID)
	case err != nil:
		return err
	}
	wait, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	var p protocol.SnapshotPushed
	select {
	case p = <-op.done:
	case <-wait.Done():
		return fmt.Errorf("%w: machine %s did not answer the fetch", ErrConflict, src.MachineID)
	}
	if p.Gone || p.Error != "" {
		return fmt.Errorf("%w: %s", ErrNotFound, p.Error)
	}
	unlock := s.lock("shadow:" + f.RepoID)
	defer unlock()
	if p.Bundle != nil {
		s.mu.Lock()
		op.digest = p.Bundle.Digest
		s.mu.Unlock()
		if err := s.fetchBlob(ctx, dir, p.Bundle.Digest); err != nil {
			return fmt.Errorf("fetch the commits' bundle: %w", err)
		}
	}
	if err := gitutil.DeleteRefsUnder(ctx, dir, protocol.SnapshotFetchRefPrefix(pullID)); err != nil {
		s.logger.Debug("drop a fetch's refs in the shadow repo failed", "repo_id", f.RepoID, "err", err)
	}
	got, err := gitutil.HaveObjects(ctx, dir, f.Commits)
	if err != nil {
		return err
	}
	if len(got) < len(f.Commits) {
		return fmt.Errorf("%w: the machine's bundle lacks the commits", ErrNotFound)
	}
	return nil
}

// latestRow is the latest turn snapshot of repoID by chats, stored or not (its machine
// and checkout hold the work).
func (s *Service) latestRow(ctx context.Context, repoID string, chats []string) (Snapshot, error) {
	var out Snapshot
	for _, c := range chats {
		rows, err := s.store.List(ctx, c)
		if err != nil {
			return Snapshot{}, err
		}
		for _, r := range rows {
			if r.RepoID == repoID && r.Checkout != "" && r.MachineID != "" && !r.CreatedAt.Before(out.CreatedAt) {
				out = r
			}
		}
	}
	if out.ID == "" {
		return Snapshot{}, fmt.Errorf("%w: no machine holds the commits", ErrNotFound)
	}
	return out, nil
}

// fetchAnswer hands a machine's answer to the commit fetch waiting for it (false: none
// waits for that pull).
func (s *Service) fetchAnswer(from fleet.Link, p protocol.SnapshotPushed) bool {
	s.mu.Lock()
	op := s.fetches[p.PullID]
	s.mu.Unlock()
	if op == nil || op.machine != from.Machine {
		return false
	}
	select {
	case op.done <- p:
	default: // answered already
	}
	return true
}

// fetchScope reports whether scope is a commit fetch of machine's (its bundle's upload).
func (s *Service) fetchScope(machine, scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.fetches[scope]
	return op != nil && op.machine == machine
}

// fetchDigests are the bundles of commit fetches in progress (the blob collector keeps
// them).
func (s *Service) fetchDigests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, op := range slices.Collect(maps.Values(s.fetches)) {
		if op.digest != "" {
			out = append(out, op.digest)
		}
	}
	return out
}
