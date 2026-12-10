package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/blob"
	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
)

// Config tunes the domain.
type Config struct {
	// DeliveredFor is how long a chat's snapshots are kept once its issue's work landed.
	DeliveredFor time.Duration
	// FileBytes caps each side of a file the file view returns.
	FileBytes int64
	// ReplayTokens caps the raw-tail history a fork, or a chat switched to another machine
	// without its agent session, starts with (tokenbudget.Estimate).
	ReplayTokens int
	// RestoreTimeout bounds a fork's or a revert's wait for the machine.
	RestoreTimeout time.Duration
}

// DefaultConfig is the domain's configuration when none is given.
var DefaultConfig = Config{DeliveredFor: 90 * 24 * time.Hour, FileBytes: 1 << 20, ReplayTokens: DefaultReplayTokens, RestoreTimeout: 10 * time.Minute}

// Deps is what a Service is built from.
type Deps struct {
	Store   Store
	Shadows Shadows
	Chats   Chats
	Repos   Repos
	// Fleet carries pulls and restores over machines' links; Blobs holds the bundles in
	// transit. Without both (or without Shadows) turns are recorded but never stored.
	Fleet   fleet.Dispatcher
	Blobs   blob.Store
	Events  *events.Bus
	Updates Updates
	Config  Config
	// Background runs the work the hub starts on its own (pulls, storing what a machine
	// pushed): the hub's shutdown cancels it and waits for it before it closes the
	// database and the shadow repos.
	Background Background
	Logger     *slog.Logger
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the snapshot domain's contract.
type Service struct {
	store   Store
	shadows Shadows
	chats   Chats
	repos   Repos
	fleet   fleet.Dispatcher
	blobs   blob.Store
	bus     *events.Bus
	updates Updates
	cfg     Config
	bg      Background
	logger  *slog.Logger
	now     func() time.Time

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// ops are the restores waiting for their machine's answer, by op id; fetches the
	// commit fetches, by pull id; captures the captures, by op id.
	ops      map[string]*restoreOp
	fetches  map[string]*fetchOp
	captures map[string]*captureOp
}

// New builds the Service and attaches it to d.Fleet: it takes snapshot.turn (spooled),
// snapshot.pushed, snapshot.restored and snapshot.captured, and pulls a machine's pending turns when it is
// current on a new link.
func New(d Deps) *Service {
	s := &Service{store: d.Store, shadows: d.Shadows, chats: d.Chats, repos: d.Repos, fleet: d.Fleet, blobs: d.Blobs, bus: d.Events,
		updates: d.Updates, cfg: d.Config, bg: d.Background,
		logger: cmp.Or(d.Logger, slog.Default()), now: d.Now, locks: map[string]*sync.Mutex{}, ops: map[string]*restoreOp{},
		fetches: map[string]*fetchOp{}, captures: map[string]*captureOp{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.cfg.DeliveredFor <= 0 {
		s.cfg.DeliveredFor = DefaultConfig.DeliveredFor
	}
	if s.cfg.FileBytes <= 0 {
		s.cfg.FileBytes = DefaultConfig.FileBytes
	}
	if s.cfg.ReplayTokens <= 0 {
		s.cfg.ReplayTokens = DefaultConfig.ReplayTokens
	}
	if s.cfg.RestoreTimeout <= 0 {
		s.cfg.RestoreTimeout = DefaultConfig.RestoreTimeout
	}
	if d.Fleet != nil {
		d.Fleet.Handle(protocol.MsgSnapshotTurn, s.onTurn)
		d.Fleet.Handle(protocol.MsgSnapshotPushed, s.onPushed)
		d.Fleet.Handle(protocol.MsgSnapshotRestored, s.onRestored)
		d.Fleet.Handle(protocol.MsgSnapshotCaptured, s.onCaptured)
		d.Fleet.Watch("", fleet.Watcher{Current: s.current})
	}
	return s
}

// stores reports whether the hub can store snapshots (shadow repos, a link, a blob store).
func (s *Service) stores() bool { return s.shadows != nil && s.fleet != nil && s.blobs != nil }

// lock serializes the work on one shadow repo (or another key).
func (s *Service) lock(key string) func() {
	s.mu.Lock()
	l := s.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[key] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// --- what a chat snapshots -----------------------------------------------------------

// RepoRef is a repo by id and name.
type RepoRef struct{ ID, Name string }

// ChatTarget is a chat about to open, as SpecFor needs it.
type ChatTarget struct {
	ChatID, ChatSID string
	// Managed are the repos of its Syre-managed checkouts (its bindings).
	Managed []RepoRef
	// Direct is the repo of its working folder when that is a person's own checkout (nil:
	// none, or not a known repo); Dir is the checkout's root.
	Direct *RepoRef
	Dir    string
}

// SpecFor is what the chat's turns snapshot (nil: nothing): its managed checkouts; else
// the checkouts Syre restored for it (a fork's, a machine switch's); else a person's own
// checkout when its repo opted in (RepoSettings.Direct).
func (s *Service) SpecFor(ctx context.Context, t ChatTarget) (*protocol.TurnSnapshotSpec, error) {
	if !s.stores() || !gitutil.ValidRefSegment(t.ChatSID) {
		return nil, nil
	}
	spec := &protocol.TurnSnapshotSpec{ChatSID: t.ChatSID}
	for _, r := range t.Managed {
		if r.ID != "" {
			spec.Repos = append(spec.Repos, protocol.SnapshotRepo{RepoID: r.ID, Repo: r.Name})
		}
	}
	if len(spec.Repos) == 0 {
		c, err := s.store.Chat(ctx, t.ChatID)
		switch {
		case err == nil:
			spec.Repos = append(spec.Repos, c.Checkouts...)
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	}
	if len(spec.Repos) == 0 && t.Direct != nil && t.Direct.ID != "" && t.Dir != "" {
		set, err := s.store.RepoSettings(ctx, t.Direct.ID)
		if err != nil {
			return nil, err
		}
		if set.Direct {
			spec.Repos = append(spec.Repos, protocol.SnapshotRepo{RepoID: t.Direct.ID, Repo: t.Direct.Name, Dir: t.Dir})
		}
	}
	if len(spec.Repos) == 0 {
		return nil, nil
	}
	return spec, nil
}

// ChatTurn is a turn about to be sent to a chat whose open carries a snapshot spec.
type ChatTurn struct {
	ChatID, ChatSID, ProjectID, IssueID, MachineID string
}

// BeginTurn numbers the chat's next turn (the seq its snapshots are named by).
func (s *Service) BeginTurn(ctx context.Context, t ChatTurn) (int, error) {
	if !gitutil.ValidRefSegment(t.ChatSID) || t.ChatID == "" {
		return 0, fmt.Errorf("%w: chat %q", ErrInvalid, t.ChatSID)
	}
	return s.store.BeginTurn(ctx, Chat{ID: t.ChatID, SID: t.ChatSID, ProjectID: t.ProjectID, IssueID: t.IssueID, MachineID: t.MachineID, CreatedAt: s.now().UTC()})
}

// TakePreamble is a chat's history for its next prompt, once: a fork's first prompt, or
// the first prompt after a machine switch without the agent's session ("" for any other
// chat, and after the first).
func (s *Service) TakePreamble(ctx context.Context, chatID string) (string, error) {
	p, err := s.store.TakePreamble(ctx, chatID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return p, err
}

// --- recording a turn ----------------------------------------------------------------

func (s *Service) onTurn(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	rec, err := protocol.DecodePayload[protocol.TurnSnapshot](env)
	if err != nil {
		s.logger.Warn("ignoring an invalid snapshot.turn", "machine", from.Machine, "err", err)
		return
	}
	rows, err := s.Record(ctx, from.Machine, rec)
	if err != nil {
		s.logger.Warn("record a turn's snapshots failed", "chat_id", rec.ChatID, "seq", rec.Seq, "err", err)
		return
	}
	for _, r := range rows {
		if r.State == StatePending {
			s.bg.Go(func(ctx context.Context) { s.pullLogged(ctx, r) })
		}
	}
}

// Record records a turn's snapshots reported by machine and returns its rows as they are
// now (a replayed record changes nothing).
func (s *Service) Record(ctx context.Context, machine string, rec protocol.TurnSnapshot) ([]Snapshot, error) {
	chat, err := s.store.Chat(ctx, rec.ChatID)
	if err != nil {
		return nil, err
	}
	if chat.SID != rec.ChatSID || rec.Seq <= 0 {
		return nil, fmt.Errorf("%w: a turn of chat %s (%s) #%d", ErrInvalid, rec.ChatID, rec.ChatSID, rec.Seq)
	}
	existing, err := s.store.List(ctx, chat.ID)
	if err != nil {
		return nil, err
	}
	at := rec.At
	if at.IsZero() {
		at = s.now()
	}
	rows := make([]Snapshot, 0, len(rec.Repos))
	for _, r := range rec.Repos {
		row := Snapshot{ID: ids.UUID(), ChatID: chat.ID, ChatSID: chat.SID, TurnID: rec.TurnID, Seq: rec.Seq, RepoID: r.RepoID, Repo: r.Repo,
			MachineID: machine, Source: r.Source, Checkout: r.Checkout, Base: r.Base, Before: r.Before, BeforeHead: r.BeforeHead,
			After: r.After, AfterHead: r.AfterHead, Error: r.Error, Skipped: r.Skipped, CreatedAt: at.UTC()}
		if row.Base == "" {
			row.Base = cmp.Or(firstBase(existing, r.RepoID), r.BeforeHead, r.AfterHead)
		}
		row.State = StatePending
		before, after := row.Refs()
		switch {
		case r.RepoID == "" || !gitutil.ValidRefSegment(gitutil.RefSegmentFor(r.Repo)):
			row.State, row.Error = StateFailed, cmp.Or(row.Error, "the snapshot names no repo")
		case !validObjects(row.Base, row.Before, row.BeforeHead, row.After, row.AfterHead):
			row.State, row.Error = StateFailed, "the snapshot names invalid commits"
		case (r.BeforeRef != "" && r.BeforeRef != before) || (r.AfterRef != "" && r.AfterRef != after):
			row.State, row.Error = StateFailed, "the snapshot's refs are not the turn's"
		case row.Before == "" && row.After == "":
			row.State = StateNone
		}
		rows = append(rows, row)
	}
	return s.store.Record(ctx, rows)
}

func firstBase(rows []Snapshot, repoID string) string {
	for _, r := range rows {
		if r.RepoID == repoID && r.Base != "" {
			return r.Base
		}
	}
	return ""
}

func validObjects(shas ...string) bool {
	for _, s := range shas {
		if s != "" && !gitutil.ValidObjectName(s) {
			return false
		}
	}
	return true
}

func nonEmpty(xs ...string) []string {
	var out []string
	for _, x := range xs {
		if x != "" && !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// --- pulling a turn's objects ---------------------------------------------------------

func (s *Service) pullLogged(ctx context.Context, r Snapshot) {
	if err := s.Pull(ctx, r.ID); err != nil {
		s.logger.Warn("pull a turn's snapshots failed", "chat_id", r.ChatID, "seq", r.Seq, "repo", r.Repo, "err", err)
	}
}

// Pull brings a pending row's objects into the shadow repo: at once when it has them,
// else by asking the machine for a bundle of what it lacks (snapshot.pull). A machine
// that is not linked is asked when it is current on its next link.
func (s *Service) Pull(ctx context.Context, id string) error {
	if !s.stores() {
		return nil
	}
	row, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if row.State != StatePending {
		return nil
	}
	defer s.lock("shadow:" + row.RepoID)()
	dir, err := s.shadows.Shadow(ctx, row.RepoID)
	if err != nil {
		return err
	}
	want := nonEmpty(row.Before, row.After)
	present, err := gitutil.HaveObjects(ctx, dir, want)
	if err != nil {
		return err
	}
	if len(present) == len(want) {
		return s.finish(ctx, dir, row)
	}
	tips, err := gitutil.RecentTurnTips(ctx, dir, 30)
	if err != nil {
		return err
	}
	have, err := gitutil.HaveObjects(ctx, dir, nonEmpty(append([]string{row.Base, row.BeforeHead, row.AfterHead, row.Before, row.After}, tips...)...))
	if err != nil {
		return err
	}
	pullID := ids.UUID()
	if err := s.store.SetPull(ctx, row.ID, pullID, ""); err != nil {
		return err
	}
	before, after := row.Refs()
	var refs []string
	if row.Before != "" {
		refs = append(refs, before)
	}
	if row.After != "" {
		refs = append(refs, after)
	}
	msg := protocol.SnapshotPull{PullID: pullID, Checkout: row.Source, Refs: refs, Have: have}
	switch err := s.fleet.Send(row.MachineID, protocol.MsgSnapshotPull, msg); {
	case err == nil, errors.Is(err, fleet.ErrNoLink), errors.Is(err, fleet.ErrBusy):
		return nil // asked again when the machine is current on a link
	default:
		return err
	}
}

// current pulls a machine's pending turns once everything it spooled was applied.
func (s *Service) current(_ context.Context, link fleet.Link) {
	if !s.stores() {
		return
	}
	s.bg.Go(func(ctx context.Context) {
		rows, err := s.store.Pending(ctx, link.Machine)
		if err != nil {
			s.logger.Warn("list pending turn snapshots failed", "machine", link.Machine, "err", err)
			return
		}
		for _, r := range rows {
			s.pullLogged(ctx, r)
		}
	})
}

func (s *Service) onPushed(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.SnapshotPushed](env)
	if err != nil || s.fetchAnswer(from, p) {
		return
	}
	row, err := s.store.ByPull(ctx, p.PullID)
	if err != nil || row.MachineID != from.Machine || row.State != StatePending {
		return // an answer to a pull a newer one replaced
	}
	s.bg.Go(func(ctx context.Context) {
		if err := s.receive(ctx, row, p); err != nil {
			s.logger.Warn("store a turn's snapshots failed", "chat_id", row.ChatID, "seq", row.Seq, "repo", row.Repo, "err", err)
		}
	})
}

// receive fetches the machine's bundle into the shadow repo and stores the row.
func (s *Service) receive(ctx context.Context, row Snapshot, p protocol.SnapshotPushed) error {
	if p.Gone || p.Error != "" {
		return s.store.Fail(ctx, row.ID, cmp.Or(p.Error, "the machine no longer has the turn's snapshots"))
	}
	defer s.lock("shadow:" + row.RepoID)()
	dir, err := s.shadows.Shadow(ctx, row.RepoID)
	if err != nil {
		return err
	}
	if p.Bundle != nil {
		if err := s.store.SetPull(ctx, row.ID, p.PullID, p.Bundle.Digest); err != nil {
			return err
		}
		if err := s.fetchBlob(ctx, dir, p.Bundle.Digest); err != nil {
			return s.store.Fail(ctx, row.ID, "the turn's bundle did not fetch: "+err.Error())
		}
	}
	return s.finish(ctx, dir, row)
}

// fetchBlob fetches the bundle blob digest into the repository dir.
func (s *Service) fetchBlob(ctx context.Context, dir, digest string) error {
	d, err := blob.ParseDigest(digest)
	if err != nil {
		return err
	}
	rc, _, err := s.blobs.Get(ctx, d)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }() // read-only
	f, err := scratch.CreateTemp("syre-snapshot-*.bundle")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }() // fetched (or useless) by then
	if _, err := io.Copy(f, rc); err != nil {
		_ = f.Close() // the copy's error is the one that matters
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return gitutil.FetchSnapshotBundle(ctx, dir, name)
}

// finish stores a row whose objects are in the shadow repo dir: its refs point at them,
// what the turn changed is recorded with TurnSnapshotted, and the machine drops its refs.
func (s *Service) finish(ctx context.Context, dir string, row Snapshot) error {
	want := nonEmpty(row.Before, row.After)
	present, err := gitutil.HaveObjects(ctx, dir, want)
	if err != nil {
		return err
	}
	if len(present) != len(want) {
		return s.store.Fail(ctx, row.ID, "the shadow repo lacks the turn's commits after the fetch")
	}
	before, after := row.Refs()
	refs := map[string]string{}
	if row.Before != "" {
		refs[before] = row.Before
	}
	if row.After != "" {
		refs[after] = row.After
	}
	if err := gitutil.SetSnapshotRefs(ctx, dir, refs); err != nil {
		return err
	}
	var diff gitutil.SnapshotDiff
	if row.After != "" {
		from := cmp.Or(row.Before, row.Base)
		if !slices.Contains(present, from) {
			if have, _ := gitutil.HaveObjects(ctx, dir, []string{from}); len(have) == 0 { //nolint:errcheck // a base the shadow lacks: no diff
				from = ""
			}
		}
		if from != "" {
			if diff, err = gitutil.DiffSnapshots(ctx, dir, from, row.After); err != nil {
				return err
			}
		}
	}
	at := s.now().UTC()
	chat, _ := s.store.Chat(ctx, row.ChatID) //nolint:errcheck // the issue is a courtesy of the event
	ev := TurnSnapshotted{ChatID: row.ChatID, ChatSID: row.ChatSID, IssueID: chat.IssueID, TurnID: row.TurnID, Seq: row.Seq, RepoID: row.RepoID,
		Repo: row.Repo, MachineID: row.MachineID, Base: row.Base, Before: row.Before, BeforeHead: row.BeforeHead, After: row.After,
		AfterHead: row.AfterHead, Stats: diff.Stats, At: at}
	ok, err := s.store.Stored(ctx, row.ID, diff.Stats, diff.Files, at, ev)
	if err != nil || !ok {
		return err
	}
	if s.bus != nil {
		s.bus.Kick()
	}
	if s.updates != nil {
		row.State, row.Stats, row.Files, row.StoredAt = StateStored, diff.Stats, diff.Files, at
		s.updates.Broadcast(protocol.FleetKindTurnSnapshot, repoView(row))
	}
	stored := protocol.SnapshotStored{ChatSID: row.ChatSID, Seq: row.Seq, Repo: row.Repo, Checkout: row.Source}
	if err := s.fleet.Send(row.MachineID, protocol.MsgSnapshotStored, stored); err != nil {
		s.logger.Debug("tell a machine its turn is stored failed; its refs stay", "machine", row.MachineID, "err", err)
	}
	return nil
}

// AcceptsUpload admits a machine's upload of a pending pull's bundle (blob.UploadScope:
// scope is the pull id).
func (s *Service) AcceptsUpload(ctx context.Context, machine, scope string) bool {
	if scope == "" {
		return false
	}
	if s.fetchScope(machine, scope) || s.captureScope(machine, scope) {
		return true
	}
	row, err := s.store.ByPull(ctx, scope)
	return err == nil && row.MachineID == machine && row.State == StatePending
}

// ReferencedDigests are the bundles still needed: pending pulls' and restores' (the blob
// collector keeps them; blob.Referrer).
func (s *Service) ReferencedDigests(ctx context.Context) ([]blob.Digest, error) {
	rows, err := s.store.Pending(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []blob.Digest
	for _, r := range rows {
		if r.Bundle != "" {
			out = append(out, blob.Digest(r.Bundle))
		}
	}
	s.mu.Lock()
	for _, op := range s.ops {
		for d := range op.digests {
			out = append(out, blob.Digest(d))
		}
	}
	s.mu.Unlock()
	for _, d := range append(s.fetchDigests(), s.captureDigests()...) {
		out = append(out, blob.Digest(d))
	}
	return out, nil
}

// repoName matches a request's repo (a name or an id) against a row.
func repoName(r Snapshot, ref string) bool {
	ref = strings.TrimSpace(ref)
	return ref == "" || r.Repo == ref || r.RepoID == ref
}
