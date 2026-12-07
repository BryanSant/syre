package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Captures: the state of checkouts now, outside any turn, brought into the hub's shadow
// repos so another machine can carry the work on (a migration, a machine switch). The
// machine snapshots each checkout (gitutil.SnapshotCapture), bundles it without what the
// shadow repo has and puts the bundle into the hub's blob store over its link; the hub
// fetches it and keeps refs/syre/capture/<op>/<repo> until the caller releases it.
//
// When the machine is not linked, the state the hub already has is the chat's latest
// stored turn (Latest): the work carries on from there.

// CaptureRepo is one checkout to capture: Dir on the machine.
type CaptureRepo struct {
	RepoID string
	Repo   string
	Dir    string
}

// CaptureRequest captures checkouts on Machine. Have are commits the shadow repos likely
// have (a checkout's base), besides their recent turn tips.
type CaptureRequest struct {
	Machine string
	Repos   []CaptureRepo
	Have    []string
}

// RepoState is a repo's work as the hub's shadow repo has it: the snapshot Commit (HEAD
// itself when the checkout was clean), HEAD, the branch ("" unknown or detached), and
// where it came from.
type RepoState struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
	Head   string `json:"head"`
	Base   string `json:"base,omitempty"`
	Branch string `json:"branch,omitempty"`
	// Source: the capture just taken, or the chat's turn Seq the hub stored.
	Source  StateSource             `json:"source"`
	Seq     int                     `json:"seq,omitzero"`
	Skipped []protocol.SnapshotSkip `json:"skipped,omitempty"`
}

// StateSource is where a RepoState came from.
type StateSource string

const (
	// SourceCapture: a capture of the checkout just now.
	SourceCapture StateSource = "capture"
	// SourceTurn: the chat's latest turn the hub stored (its machine was not linked).
	SourceTurn StateSource = "turn"
)

// Dirty reports uncommitted work in the state (a snapshot commit above HEAD).
func (r RepoState) Dirty() bool { return r.Commit != r.Head }

// Capture is a capture in the shadow repos, until Release.
type Capture struct {
	ID    string
	Repos []RepoState
}

// captureOp is a capture waiting for its machine.
type captureOp struct {
	machine string
	digests map[string]bool
	done    chan protocol.SnapshotCaptured
}

// Capture snapshots each repo's checkout on the machine now and brings it into the repo's
// shadow repo. ErrConflict: the machine is not linked, or did not answer.
func (s *Service) Capture(ctx context.Context, req CaptureRequest) (Capture, error) {
	if !s.stores() {
		return Capture{}, fmt.Errorf("%w: this hub keeps no snapshots", ErrConflict)
	}
	opID := ids.UUID()
	msg := protocol.SnapshotCapture{OpID: opID}
	for _, r := range req.Repos {
		if r.RepoID == "" || r.Dir == "" {
			return Capture{}, fmt.Errorf("%w: capture of %q", ErrInvalid, r.Repo)
		}
		dir, err := s.shadows.Shadow(ctx, r.RepoID)
		if err != nil {
			return Capture{}, err
		}
		tips, err := gitutil.RecentTurnTips(ctx, dir, 30)
		if err != nil {
			return Capture{}, err
		}
		have, err := gitutil.HaveObjects(ctx, dir, nonEmpty(append(slices.Clone(req.Have), tips...)...))
		if err != nil {
			return Capture{}, err
		}
		msg.Repos = append(msg.Repos, protocol.SnapshotCaptureRepo{Repo: r.Repo, Dir: r.Dir, Have: have})
	}
	op := &captureOp{machine: req.Machine, digests: map[string]bool{}, done: make(chan protocol.SnapshotCaptured, 1)}
	s.mu.Lock()
	s.captures[opID] = op
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.captures, opID)
		s.mu.Unlock()
	}()
	switch err := s.fleet.Send(req.Machine, protocol.MsgSnapshotCapture, msg); {
	case errors.Is(err, fleet.ErrNoLink), errors.Is(err, fleet.ErrBusy):
		return Capture{}, fmt.Errorf("%w: machine %s is not linked to the hub", ErrConflict, req.Machine)
	case err != nil:
		return Capture{}, err
	}
	wait, cancel := context.WithTimeout(ctx, s.cfg.RestoreTimeout)
	defer cancel()
	var res protocol.SnapshotCaptured
	select {
	case res = <-op.done:
	case <-wait.Done():
		return Capture{}, fmt.Errorf("%w: machine %s did not answer the capture: %w", ErrConflict, req.Machine, wait.Err())
	}
	if len(res.Repos) != len(req.Repos) {
		return Capture{}, fmt.Errorf("the machine answered %d repos of %d", len(res.Repos), len(req.Repos))
	}
	out := Capture{ID: opID}
	for i, r := range res.Repos {
		in := req.Repos[i]
		if r.Error != "" {
			s.Release(context.WithoutCancel(ctx), out)
			return Capture{}, fmt.Errorf("%w: capture %s: %s", ErrConflict, in.Repo, r.Error)
		}
		if !validObjects(r.Commit, r.Head) || r.Commit == "" {
			s.Release(context.WithoutCancel(ctx), out)
			return Capture{}, fmt.Errorf("capture %s: the machine named invalid commits", in.Repo)
		}
		if err := s.keepCapture(ctx, opID, in, r); err != nil {
			s.Release(context.WithoutCancel(ctx), out)
			return Capture{}, err
		}
		out.Repos = append(out.Repos, RepoState{RepoID: in.RepoID, Repo: in.Repo, Commit: r.Commit, Head: r.Head, Branch: r.Branch,
			Source: SourceCapture, Skipped: r.Skipped})
	}
	return out, nil
}

// keepCapture fetches a repo's capture bundle into its shadow repo and names the capture
// there.
func (s *Service) keepCapture(ctx context.Context, opID string, in CaptureRepo, r protocol.SnapshotCapturedRepo) error {
	defer s.lock("shadow:" + in.RepoID)()
	dir, err := s.shadows.Shadow(ctx, in.RepoID)
	if err != nil {
		return err
	}
	if r.Bundle != nil {
		if err := s.fetchBlob(ctx, dir, r.Bundle.Digest); err != nil {
			return fmt.Errorf("fetch the capture of %s: %w", in.Repo, err)
		}
	}
	ref, err := gitutil.CaptureRef(opID, gitutil.RefSegmentFor(in.Repo))
	if err != nil {
		return err
	}
	if err := gitutil.SetSnapshotRefs(ctx, dir, map[string]string{ref: r.Commit}); err != nil {
		return fmt.Errorf("the shadow repo of %s lacks the capture: %w", in.Repo, err)
	}
	return nil
}

// Release drops a capture's refs from the shadow repos (the work it carried moved on).
func (s *Service) Release(ctx context.Context, c Capture) {
	if c.ID == "" || s.shadows == nil {
		return
	}
	seen := map[string]bool{}
	for _, r := range c.Repos {
		if seen[r.RepoID] {
			continue
		}
		seen[r.RepoID] = true
		dir, err := s.shadows.Shadow(ctx, r.RepoID)
		if err == nil {
			err = gitutil.DeleteRefsUnder(ctx, dir, gitutil.CaptureRefPrefix+c.ID+"/")
		}
		if err != nil {
			s.logger.Warn("release a capture failed", "capture", c.ID, "repo_id", r.RepoID, "err", err)
		}
	}
}

func (s *Service) onCaptured(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotCaptured](env)
	if err != nil {
		return
	}
	s.mu.Lock()
	op := s.captures[p.OpID]
	if op != nil && op.machine == from.Machine {
		for _, r := range p.Repos {
			if r.Bundle != nil {
				op.digests[r.Bundle.Digest] = true
			}
		}
	}
	s.mu.Unlock()
	if op == nil || op.machine != from.Machine {
		return
	}
	select {
	case op.done <- p:
	default:
	}
}

// captureScope reports whether scope is a capture of machine's (its bundles' upload).
func (s *Service) captureScope(machine, scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.captures[scope]
	return op != nil && op.machine == machine
}

// captureDigests are the bundles of captures in progress (the blob collector keeps them).
func (s *Service) captureDigests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, op := range slices.Collect(maps.Values(s.captures)) {
		out = append(out, slices.Collect(maps.Keys(op.digests))...)
	}
	return out
}

// Latest is the newest work of each of the chats' repos the hub has stored: per repo its
// newest stored turn (the after snapshot, else the before). Pending is true when a newer
// turn of a repo is recorded but not stored yet (the hub lacks its objects).
func (s *Service) Latest(ctx context.Context, chats []string) (states []RepoState, pending bool, err error) {
	best := map[string]Snapshot{}
	newest := map[string]Snapshot{}
	var order []string
	for _, c := range chats {
		rows, err := s.store.List(ctx, c)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, false, err
		}
		for _, r := range rows {
			if _, ok := newest[r.RepoID]; !ok {
				order = append(order, r.RepoID)
			}
			if n, ok := newest[r.RepoID]; !ok || r.CreatedAt.After(n.CreatedAt) || (r.ChatID == n.ChatID && r.Seq > n.Seq) {
				newest[r.RepoID] = r
			}
			if r.State != StateStored {
				continue
			}
			if b, ok := best[r.RepoID]; !ok || r.CreatedAt.After(b.CreatedAt) || (r.ChatID == b.ChatID && r.Seq > b.Seq) {
				best[r.RepoID] = r
			}
		}
	}
	for _, id := range order {
		if n := newest[id]; n.State == StatePending {
			pending = true
		}
		b, ok := best[id]
		if !ok {
			continue
		}
		head := cmp.Or(b.AfterHead, b.BeforeHead)
		if b.After == "" {
			head = b.BeforeHead
		}
		states = append(states, RepoState{RepoID: b.RepoID, Repo: b.Repo, Commit: cmp.Or(b.After, b.Before), Head: head, Base: b.Base,
			Source: SourceTurn, Seq: b.Seq})
	}
	return states, pending, nil
}

// Rows are a chat's snapshot rows by turn, then repo (none for a chat the domain never
// recorded).
func (s *Service) Rows(ctx context.Context, chatID string) ([]Snapshot, error) {
	rows, err := s.store.List(ctx, chatID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return rows, err
}

// Changes is what changed in repoID between two commits its shadow repo has (none when
// either is unknown or missing there).
func (s *Service) Changes(ctx context.Context, repoID, from, to string) ([]gitutil.FileChange, error) {
	if s.shadows == nil || from == "" || to == "" || from == to {
		return nil, nil
	}
	if !validObjects(from, to) {
		return nil, fmt.Errorf("%w: commits %q..%q", ErrInvalid, from, to)
	}
	dir, err := s.shadows.Shadow(ctx, repoID)
	if err != nil {
		return nil, err
	}
	if have, err := gitutil.HaveObjects(ctx, dir, []string{from, to}); err != nil || len(have) < 2 {
		return nil, err
	}
	d, err := gitutil.DiffSnapshots(ctx, dir, from, to)
	return d.Files, err
}
