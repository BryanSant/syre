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

// Restores: a fork's new checkouts and a revert of a chat's own, both from the hub's
// shadow repo. The hub writes a bundle of the turn's refs into its blob store
// (incremental against the checkout's base; a machine that lacks the base is sent a full
// one), sends snapshot.restore and waits for the machine's answer.

// restoreOp is a restore waiting for its machine.
type restoreOp struct {
	machine string
	digests map[string]bool
	done    chan protocol.SnapshotRestored
}

// ForkRequest forks a chat from turn Seq onto Machine (an id, sid or name; "": the chat's
// own machine).
type ForkRequest struct {
	Chat    string
	Seq     int
	Machine string
}

// RestoredRepo is a repo's checkout a restore made or reverted.
type RestoredRepo struct {
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	Path   string `json:"path"`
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
	msg := protocol.SnapshotRestore{OpID: ids.UUID(), Mode: protocol.SnapshotRestoreCheckout, ChatSID: forkSID}
	for _, r := range at {
		src, err := s.repos.Source(ctx, r.RepoID, machine)
		if err != nil {
			return ForkResult{}, err
		}
		msg.Repos = append(msg.Repos, protocol.SnapshotRestoreRepo{RepoID: r.RepoID, Repo: r.Repo, Target: cmp.Or(r.After, r.Before), Source: &src})
	}
	res, err := s.restore(ctx, machine, msg, at)
	if err != nil {
		return ForkResult{}, err
	}
	out := ForkResult{MachineID: machine, FromSeq: req.Seq}
	var spec []protocol.SnapshotRepo
	for i, r := range res.Repos {
		out.Repos = append(out.Repos, RestoredRepo{RepoID: at[i].RepoID, Repo: r.Repo, Path: r.Path})
		spec = append(spec, protocol.SnapshotRepo{RepoID: at[i].RepoID, Repo: at[i].Repo, Dir: r.Path})
	}
	out.Cwd = out.Repos[0].Path
	if len(out.Repos) > 1 {
		out.Cwd = parentDir(out.Repos[0].Path)
	}
	out.Native = machine == info.MachineID && req.Seq == latestSeq(rows) && info.NativeFork
	preamble := ""
	if !out.Native {
		if preamble, err = s.replay(ctx, info, rows, req.Seq); err != nil {
			return ForkResult{}, err
		}
	}
	title := "Fork of " + cmp.Or(info.Title, info.SID) + " at turn " + strconv.Itoa(req.Seq)
	chat, err := s.chats.Create(ctx, NewChat{From: info, MachineID: machine, Cwd: out.Cwd, Title: title, Native: out.Native})
	if err != nil {
		return ForkResult{}, err
	}
	out.ChatID, out.ChatSID = chat.ID, chat.SID
	if err := s.store.PutFork(ctx, Fork{ChatID: chat.ID, FromChatID: info.ID, FromSeq: req.Seq, MachineID: machine, Repos: spec,
		Preamble: preamble, Native: out.Native, CreatedAt: s.now().UTC()}); err != nil {
		return ForkResult{}, err
	}
	s.logger.Info("chat forked from a turn", "from", info.SID, "seq", req.Seq, "chat", chat.SID, "machine", machine, "native", out.Native)
	return out, nil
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
	msg := protocol.SnapshotRestore{OpID: ids.UUID(), Mode: protocol.SnapshotRestoreRevert, ChatSID: info.SID}
	for _, r := range at {
		worktree := r.Worktree
		for _, later := range rows {
			if later.RepoID == r.RepoID && later.Seq >= r.Seq && later.Worktree != "" {
				worktree = later.Worktree // where the chat works in it now
			}
		}
		msg.Repos = append(msg.Repos, protocol.SnapshotRestoreRepo{RepoID: r.RepoID, Repo: r.Repo, Target: cmp.Or(r.After, r.Before), Worktree: worktree})
	}
	res, err := s.restore(ctx, info.MachineID, msg, at)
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

// restore sends msg (one repo per row of at) to machine with a bundle per repo and waits
// for its answer; repos whose machine lacked the bundle's base are sent a full bundle.
func (s *Service) restore(ctx context.Context, machine string, msg protocol.SnapshotRestore, at []Snapshot) (protocol.SnapshotRestored, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RestoreTimeout)
	defer cancel()
	full := make([]bool, len(at))
	for attempt := 0; ; attempt++ {
		for i, r := range at {
			var have []string
			if !full[i] {
				have = []string{r.Base}
			}
			b, err := s.bundle(ctx, r, have)
			if err != nil {
				return protocol.SnapshotRestored{}, err
			}
			msg.Repos[i].Bundle = b
		}
		res, err := s.send(ctx, machine, msg)
		if err != nil {
			return protocol.SnapshotRestored{}, err
		}
		if len(res.Repos) != len(at) {
			return protocol.SnapshotRestored{}, fmt.Errorf("the machine answered %d repos of %d", len(res.Repos), len(at))
		}
		again := false
		var errs []error
		for i, r := range res.Repos {
			switch {
			case r.Missing && !full[i] && attempt == 0:
				full[i], again = true, true
			case r.Error != "":
				errs = append(errs, fmt.Errorf("%s: %s", r.Repo, r.Error))
			}
		}
		if again && len(errs) == 0 {
			msg.OpID = ids.UUID()
			continue
		}
		if len(errs) > 0 {
			return protocol.SnapshotRestored{}, fmt.Errorf("%w: %w", ErrConflict, errors.Join(errs...))
		}
		return res, nil
	}
}

// bundle puts a bundle of row's refs, without what have reaches, into the blob store
// (nil: the receiver has everything).
func (s *Service) bundle(ctx context.Context, row Snapshot, have []string) (*protocol.SnapshotBundle, error) {
	defer s.lock("shadow:" + row.RepoID)()
	dir, err := s.shadows.Shadow(ctx, row.RepoID)
	if err != nil {
		return nil, err
	}
	before, after := row.Refs()
	refs := []string{}
	if row.Before != "" {
		refs = append(refs, before)
	}
	if row.After != "" {
		refs = append(refs, after)
	}
	f, err := os.CreateTemp("", "syre-restore-*.bundle")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	_ = f.Close()                          // git writes the file; the handle only reserved its name
	defer func() { _ = os.Remove(name) }() // in the blob store (or not wanted) by then
	ok, err := gitutil.WriteSnapshotBundle(ctx, dir, name, refs, have)
	if err != nil || !ok {
		return nil, err
	}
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

// --- the raw-tail replay ---------------------------------------------------------------

// replay is the conversation of the chat up to the end of turn seq, verbatim, newest kept
// when it is over the budget (a pointer line says what was left out). Deterministic: no
// model summarizes it.
func (s *Service) replay(ctx context.Context, info ChatInfo, rows []Snapshot, seq int) (string, error) {
	entries, err := s.chats.Transcript(ctx, info.ID)
	if err != nil {
		return "", err
	}
	later := map[string]bool{}
	for _, r := range rows {
		if r.Seq > seq && r.TurnID != "" {
			later[r.TurnID] = true
		}
	}
	var lines []string
	for _, e := range entries {
		if later[e.TurnID] {
			break
		}
		text := strings.TrimSpace(e.Text)
		if text == "" {
			continue
		}
		lines = append(lines, "["+string(e.Kind)+"] "+text)
	}
	budget := s.cfg.ReplayBytes
	keep := len(lines)
	used := 0
	for keep > 0 && used+len(lines[keep-1])+1 <= budget {
		used += len(lines[keep-1]) + 1
		keep--
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<syre-session-history chat=%q up_to_turn=\"%d\">\n", info.SID, seq)
	fmt.Fprintf(&b, "This chat was forked from chat %s at the end of its turn %d; its checkout is that turn's. ", info.SID, seq)
	b.WriteString("Below is that chat's conversation up to then, verbatim, oldest first. Continue from it.\n")
	if keep > 0 {
		fmt.Fprintf(&b, "(The %d oldest of %d entries are left out; chat %s has them.)\n", keep, len(lines), info.SID)
	}
	for _, l := range lines[keep:] {
		b.WriteString(l + "\n")
	}
	b.WriteString("</syre-session-history>")
	return b.String(), nil
}
