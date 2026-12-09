package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// Restores: checkouts of snapshots the hub's shadow repo holds on a machine (a fork's, a
// migration's, a machine switch's, an epic's integration branch), a revert of a chat's own
// checkout, and the removal of checkouts a restore made. The hub writes a bundle of each
// repo's snapshot into its blob store (incremental against a commit the machine is likely
// to have; a machine that lacks it is sent a full one), sends snapshot.restore and waits
// for the machine's answer.

// restoreOp is a restore waiting for its machine.
type restoreOp struct {
	machine string
	digests map[string]bool
	done    chan protocol.SnapshotRestored
}

// PlaceRepo is one repo of a checkout restore: Target is a commit the shadow repo has (a
// snapshot commit, or a plain one), Base a commit the machine probably has (the bundle
// leaves out what it reaches), Branch the checkout's branch.
type PlaceRepo struct {
	RepoID string
	Repo   string
	Target string
	Base   string
	Branch string
}

// PlaceRequest restores checkouts of snapshots on Machine at
// <work root>/.syre/checkouts/<Dir>/<repo>: every repo, or none.
type PlaceRequest struct {
	Machine string
	Dir     string
	Repos   []PlaceRepo
}

// RestoredRepo is a repo's checkout a restore made, reused or reverted: Source is the
// repository on the machine it was cloned from.
type RestoredRepo struct {
	RepoID  string `json:"repo_id"`
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Source  string `json:"source,omitempty"`
	Reused  bool   `json:"reused,omitzero"`
	Stashed string `json:"stashed,omitempty"`
}

// Place restores each repo's snapshot as a checkout on the machine (docs/design/snapshots.md,
// "Restores"): HEAD at the snapshot's HEAD on the repo's branch, its uncommitted work
// uncommitted again, prepared from the repo's .syre/checkout.toml; a checkout Syre made
// there before (an earlier run of the same work) is reused. It works whatever machine took
// the snapshot, and whether that machine is linked.
func (s *Service) Place(ctx context.Context, req PlaceRequest) ([]RestoredRepo, error) {
	if !s.stores() {
		return nil, fmt.Errorf("%w: this hub keeps no snapshots", ErrConflict)
	}
	if len(req.Repos) == 0 {
		return nil, fmt.Errorf("%w: nothing to restore", ErrInvalid)
	}
	if !gitutil.ValidRefSegment(req.Dir) {
		return nil, fmt.Errorf("%w: checkout folder %q", ErrInvalid, req.Dir)
	}
	msg := protocol.SnapshotRestore{Mode: protocol.SnapshotRestoreCheckout, Dir: req.Dir}
	for _, r := range req.Repos {
		if !gitutil.ValidObjectName(r.Target) || !gitutil.ValidRef("heads/"+r.Branch) {
			return nil, fmt.Errorf("%w: restore of %s at %q on %q", ErrInvalid, r.Repo, r.Target, r.Branch)
		}
		src, err := s.repos.Source(ctx, r.RepoID, req.Machine)
		if err != nil {
			return nil, err
		}
		msg.Repos = append(msg.Repos, protocol.SnapshotRestoreRepo{RepoID: r.RepoID, Repo: r.Repo, Target: r.Target, Branch: r.Branch, Source: &src})
	}
	res, err := s.restore(ctx, req.Machine, msg, req.Repos)
	if err != nil {
		return nil, err
	}
	out := make([]RestoredRepo, 0, len(res.Repos))
	for i, r := range res.Repos {
		out = append(out, RestoredRepo{RepoID: req.Repos[i].RepoID, Repo: r.Repo, Path: r.Path, Source: r.Source, Reused: r.Reused, Stashed: r.Stashed})
	}
	return out, nil
}

// Unplace removes the checkouts a Place made on machine (not the ones it reused): a later
// step of the work they were for failed.
func (s *Service) Unplace(ctx context.Context, machine string, placed []RestoredRepo) error {
	msg := protocol.SnapshotRestore{OpID: ids.UUID(), Mode: protocol.SnapshotRestoreRemove}
	for _, r := range placed {
		if !r.Reused && r.Path != "" {
			msg.Repos = append(msg.Repos, protocol.SnapshotRestoreRepo{RepoID: r.RepoID, Repo: r.Repo, Checkout: r.Path})
		}
	}
	if len(msg.Repos) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RestoreTimeout)
	defer cancel()
	res, err := s.send(ctx, machine, msg)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range res.Repos {
		if r.Error != "" {
			errs = append(errs, fmt.Errorf("%s: %s", r.Repo, r.Error))
		}
	}
	return errors.Join(errs...)
}

// ForkRequest forks a chat from turn Seq onto Machine (an id, sid or name; "": the chat's
// own machine).
type ForkRequest struct {
	Chat    string
	Seq     int
	Machine string
}

// ForkResult is the forked chat.
type ForkResult struct {
	ChatID    string         `json:"chat_id"`
	ChatSID   string         `json:"chat_sid"`
	MachineID string         `json:"machine_id"`
	Cwd       string         `json:"cwd"`
	FromSeq   int            `json:"from_seq"`
	Native    bool           `json:"native"`
	Repos     []RestoredRepo `json:"repos"`
}

// Fork starts a new chat whose checkouts are the chat's at the end of turn seq, restored
// on the chosen machine from the hub's shadow repo, and whose context is the
// conversation up to that turn: the agent's own session forked when it can (the chat's
// latest turn, on its machine and account, an agent that forks), else a deterministic
// raw-tail replay of the transcript that its first prompt carries (no summary).
func (s *Service) Fork(ctx context.Context, req ForkRequest) (ForkResult, error) {
	info, rows, at, err := s.turn(ctx, req.Chat, req.Seq)
	if err != nil {
		return ForkResult{}, err
	}
	machine := info.MachineID
	if strings.TrimSpace(req.Machine) != "" {
		if machine, err = s.repos.Machine(ctx, req.Machine); err != nil {
			return ForkResult{}, err
		}
	}
	if machine == "" {
		return ForkResult{}, fmt.Errorf("%w: no machine to fork chat %s onto", ErrInvalid, info.SID)
	}
	forkSID := "fk" + strings.ReplaceAll(ids.UUID(), "-", "")[20:]
	place := PlaceRequest{Machine: machine, Dir: forkSID}
	for _, r := range at {
		place.Repos = append(place.Repos, PlaceRepo{RepoID: r.RepoID, Repo: r.Repo, Target: cmp.Or(r.After, r.Before), Base: r.Base,
			Branch: "syre/fork/" + forkSID})
	}
	restored, err := s.Place(ctx, place)
	if err != nil {
		return ForkResult{}, err
	}
	out := ForkResult{MachineID: machine, FromSeq: req.Seq, Repos: restored}
	var spec []protocol.SnapshotRepo
	for _, r := range restored {
		spec = append(spec, protocol.SnapshotRepo{RepoID: r.RepoID, Repo: r.Repo, Dir: r.Path})
	}
	out.Cwd = CheckoutsCwd(restored)
	out.Native = machine == info.MachineID && req.Seq == latestSeq(rows) && info.NativeFork
	preamble := ""
	if !out.Native {
		h, err := s.History(ctx, info, rows, req.Seq, s.cfg.ReplayTokens)
		if err != nil {
			return ForkResult{}, err
		}
		preamble = h.Preamble(fmt.Sprintf("This chat was forked from chat %s at the end of its turn %d; its checkout is that turn's. ", info.SID, req.Seq))
	}
	title := "Fork of " + cmp.Or(info.Title, info.SID) + " at turn " + strconv.Itoa(req.Seq)
	chat, err := s.chats.Create(ctx, NewChat{From: info, MachineID: machine, Cwd: out.Cwd, Title: title, Native: out.Native})
	if err != nil {
		return ForkResult{}, err
	}
	out.ChatID, out.ChatSID = chat.ID, chat.SID
	now := s.now().UTC()
	if err := s.store.PutFork(ctx, Fork{ChatID: chat.ID, FromChatID: info.ID, FromSeq: req.Seq, MachineID: machine,
		Native: out.Native, CreatedAt: now}); err != nil {
		return ForkResult{}, err
	}
	if err := s.store.SetCheckouts(ctx, Chat{ID: chat.ID, SID: chat.SID, ProjectID: chat.ProjectID, MachineID: machine, CreatedAt: now}, spec); err != nil {
		return ForkResult{}, err
	}
	if preamble != "" {
		if err := s.store.PutPreamble(ctx, chat.ID, preamble, now); err != nil {
			return ForkResult{}, err
		}
	}
	s.logger.Info("chat forked from a turn", "from", info.SID, "seq", req.Seq, "chat", chat.SID, "machine", machine, "native", out.Native)
	return out, nil
}

// Moved records the checkouts Syre restored for a chat that moved to another machine
// (a machine switch): its turns snapshot them from then on, unless it has managed
// checkouts.
func (s *Service) Moved(ctx context.Context, c Chat, repos []RestoredRepo) error {
	spec := make([]protocol.SnapshotRepo, 0, len(repos))
	for _, r := range repos {
		spec = append(spec, protocol.SnapshotRepo{RepoID: r.RepoID, Repo: r.Repo, Dir: r.Path})
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = s.now().UTC()
	}
	return s.store.SetCheckouts(ctx, c, spec)
}

// CheckoutsCwd is where a chat works in restored checkouts: the one checkout, or the
// folder holding several.
func CheckoutsCwd(repos []RestoredRepo) string {
	if len(repos) == 0 {
		return ""
	}
	if len(repos) == 1 {
		return repos[0].Path
	}
	return parentDir(repos[0].Path)
}

// RevertResult is a revert's checkouts.
type RevertResult struct {
	ChatID string         `json:"chat_id"`
	Seq    int            `json:"seq"`
	Repos  []RestoredRepo `json:"repos"`
}

// Revert puts the chat's own checkouts back to the end of turn seq, on its machine: their
// commits and uncommitted work as they were then (gitutil.RevertToSnapshot). It refuses
// while a turn runs, and the machine refuses a branch already merged into the default
// branch.
func (s *Service) Revert(ctx context.Context, chatRef string, seq int) (RevertResult, error) {
	info, rows, at, err := s.turn(ctx, chatRef, seq)
	if err != nil {
		return RevertResult{}, err
	}
	if info.Busy {
		return RevertResult{}, fmt.Errorf("%w: chat %s is working; revert it once its turn ended", ErrConflict, info.SID)
	}
	msg := protocol.SnapshotRestore{Mode: protocol.SnapshotRestoreRevert}
	var targets []PlaceRepo
	for _, r := range at {
		checkout := r.Checkout
		for _, later := range rows {
			if later.RepoID == r.RepoID && later.Seq >= r.Seq && later.Checkout != "" {
				checkout = later.Checkout // where the chat works in it now
			}
		}
		target := cmp.Or(r.After, r.Before)
		msg.Repos = append(msg.Repos, protocol.SnapshotRestoreRepo{RepoID: r.RepoID, Repo: r.Repo, Target: target, Checkout: checkout})
		targets = append(targets, PlaceRepo{RepoID: r.RepoID, Repo: r.Repo, Target: target, Base: r.Base})
	}
	res, err := s.restore(ctx, info.MachineID, msg, targets)
	if err != nil {
		return RevertResult{}, err
	}
	out := RevertResult{ChatID: info.ID, Seq: seq}
	for i, r := range res.Repos {
		out.Repos = append(out.Repos, RestoredRepo{RepoID: at[i].RepoID, Repo: r.Repo, Path: r.Path})
	}
	s.logger.Info("chat reverted to a turn", "chat", info.SID, "seq", seq, "machine", info.MachineID)
	return out, nil
}

// turn is a chat, its rows and the stored rows of turn seq (every repo's stored).
func (s *Service) turn(ctx context.Context, chatRef string, seq int) (ChatInfo, []Snapshot, []Snapshot, error) {
	if !s.stores() {
		return ChatInfo{}, nil, nil, fmt.Errorf("%w: this hub keeps no snapshots", ErrConflict)
	}
	info, err := s.chats.Chat(ctx, chatRef)
	if err != nil {
		return ChatInfo{}, nil, nil, err
	}
	rows, err := s.store.List(ctx, info.ID)
	if err != nil {
		return ChatInfo{}, nil, nil, err
	}
	at := turnsAt(rows, seq)
	var stored []Snapshot
	for _, r := range at {
		switch r.State {
		case StateStored:
			stored = append(stored, r)
		case StatePending:
			return ChatInfo{}, nil, nil, fmt.Errorf("%w: turn %d of chat %s is not on the hub yet", ErrConflict, seq, info.SID)
		case StateFailed, StateNone:
		}
	}
	if len(stored) == 0 {
		return ChatInfo{}, nil, nil, fmt.Errorf("%w: turn %d of chat %s has no stored snapshot", ErrNotFound, seq, info.SID)
	}
	return info, rows, stored, nil
}

// restore sends msg (one repo per entry of targets) to machine with a bundle per repo and
// waits for its answer; repos whose machine lacked the bundle's base are sent a full
// bundle.
func (s *Service) restore(ctx context.Context, machine string, msg protocol.SnapshotRestore, targets []PlaceRepo) (protocol.SnapshotRestored, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RestoreTimeout)
	defer cancel()
	full := make([]bool, len(targets))
	for attempt := 0; ; attempt++ {
		msg.OpID = ids.UUID()
		for i, r := range targets {
			var have []string
			if !full[i] && r.Base != "" {
				have = []string{r.Base}
			}
			b, err := s.bundle(ctx, msg.OpID, r, have)
			if err != nil {
				return protocol.SnapshotRestored{}, err
			}
			msg.Repos[i].Bundle = b
		}
		res, err := s.send(ctx, machine, msg)
		if err != nil {
			return protocol.SnapshotRestored{}, err
		}
		if len(res.Repos) != len(targets) {
			return protocol.SnapshotRestored{}, fmt.Errorf("the machine answered %d repos of %d", len(res.Repos), len(targets))
		}
		again := false
		var errs []error
		for i, r := range res.Repos {
			switch {
			case r.Missing && !full[i] && attempt == 0:
				full[i], again = true, true
			case r.Aborted:
			case r.Error != "":
				errs = append(errs, fmt.Errorf("%s: %s", r.Repo, r.Error))
			}
		}
		if again && len(errs) == 0 {
			continue
		}
		if len(errs) > 0 {
			// A checkout the failed restore reused stays moved: say where its work went.
			for _, r := range res.Repos {
				if r.Stashed != "" {
					errs = append(errs, fmt.Errorf("%s: what its checkout had uncommitted is in the stash %q", r.Repo, r.Stashed))
				}
			}
			return protocol.SnapshotRestored{}, fmt.Errorf("%w: %w", ErrConflict, errors.Join(errs...))
		}
		return res, nil
	}
}

// bundle puts a bundle of r's target, without what have reaches, into the blob store (nil:
// the receiver has everything). The bundle names the target
// refs/syre/place/<op>/<repo> (protocol.SnapshotPlaceRefPrefix); the shadow repo keeps
// that ref only while the bundle is written.
func (s *Service) bundle(ctx context.Context, opID string, r PlaceRepo, have []string) (*protocol.SnapshotBundle, error) {
	defer s.lock("shadow:" + r.RepoID)()
	dir, err := s.shadows.Shadow(ctx, r.RepoID)
	if err != nil {
		return nil, err
	}
	ref := protocol.SnapshotPlaceRefPrefix(opID) + gitutil.RefSegmentFor(r.Repo)
	if err := gitutil.SetSnapshotRefs(ctx, dir, map[string]string{ref: r.Target}); err != nil {
		return nil, fmt.Errorf("%w: the shadow repo of %s lacks %s: %w", ErrNotFound, r.Repo, r.Target, err)
	}
	defer func() {
		if err := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), dir, protocol.SnapshotPlaceRefPrefix(opID)); err != nil {
			s.logger.Debug("drop a restore's ref in the shadow repo failed", "repo_id", r.RepoID, "err", err)
		}
	}()
	f, err := os.CreateTemp(gitutil.TempDir(), "syre-restore-*.bundle")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	_ = f.Close()                          // git writes the file; the handle only reserved its name
	defer func() { _ = os.Remove(name) }() // in the blob store (or not wanted) by then
	ok, err := gitutil.WriteSnapshotBundle(ctx, dir, name, []string{ref}, have)
	if err != nil || !ok {
		return nil, err
	}
	return s.putBlob(ctx, name)
}

// putBlob puts the file into the blob store.
func (s *Service) putBlob(ctx context.Context, name string) (*protocol.SnapshotBundle, error) {
	rf, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	d, size, err := blob.DigestReader(rf)
	_ = rf.Close() // read-only
	if err != nil {
		return nil, err
	}
	rf, err = os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rf.Close() }() // read-only
	if _, err := s.blobs.Put(ctx, d, size, rf); err != nil {
		return nil, fmt.Errorf("keep the bundle: %w", err)
	}
	return &protocol.SnapshotBundle{Digest: string(d), Size: size}, nil
}

// send sends a restore and waits for the machine's answer.
func (s *Service) send(ctx context.Context, machine string, msg protocol.SnapshotRestore) (protocol.SnapshotRestored, error) {
	op := &restoreOp{machine: machine, digests: map[string]bool{}, done: make(chan protocol.SnapshotRestored, 1)}
	for _, r := range msg.Repos {
		if r.Bundle != nil {
			op.digests[r.Bundle.Digest] = true
		}
	}
	s.mu.Lock()
	s.ops[msg.OpID] = op
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.ops, msg.OpID)
		s.mu.Unlock()
	}()
	switch err := s.fleet.Send(machine, protocol.MsgSnapshotRestore, msg); {
	case errors.Is(err, fleet.ErrNoLink):
		return protocol.SnapshotRestored{}, fmt.Errorf("%w: machine %s is not linked to the hub", ErrConflict, machine)
	case err != nil:
		return protocol.SnapshotRestored{}, err
	}
	select {
	case res := <-op.done:
		return res, nil
	case <-ctx.Done():
		return protocol.SnapshotRestored{}, fmt.Errorf("%w: machine %s did not finish the restore: %w", ErrConflict, machine, ctx.Err())
	}
}

func (s *Service) onRestored(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotRestored](env)
	if err != nil {
		return
	}
	s.mu.Lock()
	op := s.ops[p.OpID]
	s.mu.Unlock()
	if op == nil || op.machine != from.Machine {
		return
	}
	select {
	case op.done <- p:
	default:
	}
}

// AcceptsDownload admits a machine's download of a restore's bundle (blob.DownloadScope:
// scope is the restore's op id).
func (s *Service) AcceptsDownload(_ context.Context, machine, scope string, d blob.Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.ops[scope]
	return op != nil && op.machine == machine && op.digests[string(d)]
}

// parentDir is a machine's path's folder (a machine's paths use its own separators).
func parentDir(p string) string {
	i := strings.LastIndexAny(p, `/\`)
	if i <= 0 {
		return p
	}
	return p[:i]
}
