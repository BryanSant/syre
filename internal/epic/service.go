package epic

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Config tunes the domain.
type Config struct {
	// GateTimeout bounds the final gate's wait for its machine.
	GateTimeout time.Duration
}

// Deps is what a Service is built from.
type Deps struct {
	Store     Store
	Work      Work
	Snapshots Snapshots
	Shadows   Shadows
	Blobs     blob.Store
	Fleet     fleet.Dispatcher
	Updates   Updates
	Config    Config
	// Background runs the work the hub starts on its own (the final gates, fetching a
	// child's head): the hub's shutdown cancels it and waits for it before it closes the
	// database and the shadow repos.
	Background Background
	Logger     *slog.Logger
	Now        func() time.Time
}

// Background runs work on the hub's lifetime.
type Background interface {
	// Go runs fn on a goroutine the hub waits for, with the hub's lifetime context; it
	// reports false (and does not run fn) once the hub is shutting down.
	Go(fn func(ctx context.Context)) bool
}

// Service is the epic consolidator's contract.
type Service struct {
	store     Store
	work      Work
	snaps     Snapshots
	shadows   Shadows
	blobs     blob.Store
	fleet     fleet.Dispatcher
	updates   Updates
	cfg       Config
	bg        Background
	logger    *slog.Logger
	now       func() time.Time
	mu        sync.Mutex
	locks     map[string]*sync.Mutex
	starts    map[string]startEntry // (repo, tip, merge) -> the bundle handed out
	downloads map[string]map[string]bool
	gates     map[string]*gateOp
	fetching  map[string]bool // syncs whose head is being fetched
}

// startEntry is a fan-out bundle in the blob store.
type startEntry struct {
	bundle *protocol.SnapshotBundle
}

// New builds the Service and attaches it to d.Fleet (pipeline.gated).
func New(d Deps) *Service {
	s := &Service{store: d.Store, work: d.Work, snaps: d.Snapshots, shadows: d.Shadows, blobs: d.Blobs, fleet: d.Fleet,
		updates: d.Updates, cfg: d.Config, bg: d.Background,
		logger: cmp.Or(d.Logger, slog.Default()), now: d.Now, locks: map[string]*sync.Mutex{}, starts: map[string]startEntry{},
		downloads: map[string]map[string]bool{}, gates: map[string]*gateOp{}, fetching: map[string]bool{}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.cfg.GateTimeout <= 0 {
		s.cfg.GateTimeout = 2 * time.Hour
	}
	if d.Fleet != nil {
		d.Fleet.Handle(protocol.MsgPipelineGated, s.onGated)
	}
	return s
}

// works reports whether the hub can consolidate (shadow repos, a blob store, a link).
func (s *Service) works() bool { return s.shadows != nil && s.blobs != nil && s.fleet != nil }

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

// --- fan-out -----------------------------------------------------------------------------

// StartFor is where a checkout of repoID for issueID starts (nil: as usual, from its base
// branch): an epic's child starts from the epic's integration branch once the branch
// exists (with the default branch's newest head merged in first, when the hub has it); a
// conflict-resolution issue starts there with the conflicting work (a child's, or the
// default branch's head) merged in, its conflicts left for the agent.
func (s *Service) StartFor(ctx context.Context, issueID, repoID string) (*protocol.CheckoutStart, error) {
	if !s.works() || issueID == "" || repoID == "" {
		return nil, nil
	}
	epic, ok, err := s.work.EpicOf(ctx, issueID)
	if err != nil || !ok {
		return nil, err
	}
	unlock := s.lock("epic:" + epic.ID)
	s.syncAll(ctx, epic, repoID)
	unlock()
	br, err := s.store.Branch(ctx, epic.ID, repoID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	merge := ""
	merges, err := s.store.Merges(ctx, epic.ID)
	if err != nil {
		return nil, err
	}
	for _, m := range merges {
		if m.Resolution == issueID && m.RepoID == repoID && m.State == MergeConflict {
			merge = m.Head
		}
	}
	syncs, err := s.store.Syncs(ctx, epic.ID)
	if err != nil {
		return nil, err
	}
	for _, sy := range syncs {
		if sy.Resolution == issueID && sy.RepoID == repoID && sy.State == SyncConflict {
			merge = sy.Head
		}
	}
	b, err := s.startBundle(ctx, br, merge)
	if err != nil {
		return nil, err
	}
	scope := "epic:" + epic.ID
	if b != nil {
		s.mu.Lock()
		if s.downloads[scope] == nil {
			s.downloads[scope] = map[string]bool{}
		}
		s.downloads[scope][b.Digest] = true
		s.mu.Unlock()
	}
	return &protocol.CheckoutStart{Commit: br.Tip, Merge: merge, Bundle: b, Scope: scope, Branch: br.Name}, nil
}

// startBundle is a bundle of the branch's tip (and merge) without its base, in the blob
// store; made once per tip.
func (s *Service) startBundle(ctx context.Context, br Branch, merge string) (*protocol.SnapshotBundle, error) {
	key := br.RepoID + "\x00" + br.Tip + "\x00" + merge
	s.mu.Lock()
	e, ok := s.starts[key]
	s.mu.Unlock()
	if ok {
		if _, err := s.blobs.Stat(ctx, blob.Digest(e.bundle.Digest)); err == nil {
			return e.bundle, nil
		}
	}
	defer s.lock("shadow:" + br.RepoID)()
	dir, err := s.shadows.Shadow(ctx, br.RepoID)
	if err != nil {
		return nil, err
	}
	op := ids.UUID()
	prefix := protocol.SnapshotPlaceRefPrefix(op)
	refs := map[string]string{prefix + "tip": br.Tip}
	if merge != "" {
		refs[prefix+"merge"] = merge
	}
	if err := gitutil.SetSnapshotRefs(ctx, dir, refs); err != nil {
		return nil, err
	}
	defer func() {
		if err := gitutil.DeleteRefsUnder(context.WithoutCancel(ctx), dir, prefix); err != nil {
			s.logger.Debug("drop a fan-out's refs failed", "repo_id", br.RepoID, "err", err)
		}
	}()
	f, err := scratch.CreateTemp("syre-fanout-*.bundle")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	_ = f.Close()                          // git writes the file; the handle only reserved its name
	defer func() { _ = os.Remove(name) }() // in the blob store by then
	names := make([]string, 0, len(refs))
	for r := range refs {
		names = append(names, r)
	}
	slices.Sort(names)
	ok, err = gitutil.WriteSnapshotBundle(ctx, dir, name, names, []string{br.Base})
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
		return nil, err
	}
	b := &protocol.SnapshotBundle{Digest: string(d), Size: size}
	s.mu.Lock()
	s.starts[key] = startEntry{bundle: b}
	s.mu.Unlock()
	return b, nil
}

// AcceptsDownload admits a machine's download of a fan-out bundle (blob.DownloadScope:
// scope is epic:<epic id>).
func (s *Service) AcceptsDownload(_ context.Context, _, scope string, d blob.Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloads[scope][string(d)]
}

// ReferencedDigests keeps the fan-out bundles handed out (blob.Referrer).
func (s *Service) ReferencedDigests(context.Context) ([]blob.Digest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []blob.Digest
	for _, e := range s.starts {
		out = append(out, blob.Digest(e.bundle.Digest))
	}
	return out, nil
}

// Consolidated reports whether the issue's work lands through its epic's integration
// branch (an epic's child): its own delivery does not push it anywhere.
func (s *Service) Consolidated(ctx context.Context, issueID string) bool {
	if !s.works() || issueID == "" {
		return false
	}
	_, ok, err := s.work.EpicOf(ctx, issueID)
	return err == nil && ok
}

// --- fan-in ------------------------------------------------------------------------------

// OnIssueReviewReady queues an epic child's fan-in for each of its repos and merges what
// the hub has.
func (s *Service) OnIssueReviewReady(ctx context.Context, _ events.Meta, ev events.IssueReviewReady) error {
	if !s.works() {
		return nil
	}
	epic, ok, err := s.work.EpicOf(ctx, ev.IssueID)
	if err != nil || !ok {
		return err
	}
	child, err := s.work.Issue(ctx, ev.IssueID)
	if err != nil {
		return err
	}
	repos, err := s.work.Repos(ctx, ev.IssueID)
	if err != nil {
		return err
	}
	for _, r := range repos {
		if _, err := s.store.QueueMerge(ctx, Merge{ID: ids.UUID(), EpicID: epic.ID, ProjectID: epic.ProjectID, IssueID: child.ID, IssueSID: child.SID, RepoID: r.ID,
			Repo: r.Name, State: MergePending, CreatedAt: s.now().UTC(), UpdatedAt: s.now().UTC()}); err != nil {
			return err
		}
	}
	return s.Process(ctx, epic.ID)
}

// OnTurnSnapshotted retries the pending fan-ins of the turn's issue's epic (a merge waits
// for the child's latest turn to be on the hub).
func (s *Service) OnTurnSnapshotted(ctx context.Context, _ events.Meta, ev snapshot.TurnSnapshotted) error {
	if !s.works() || ev.IssueID == "" {
		return nil
	}
	epic, ok, err := s.work.EpicOf(ctx, ev.IssueID)
	if err != nil || !ok {
		return err
	}
	return s.Process(ctx, epic.ID)
}

// Reconcile processes every epic with work under way (at the hub's start).
func (s *Service) Reconcile(ctx context.Context) {
	if !s.works() {
		return
	}
	epics, err := s.store.Epics(ctx)
	if err != nil {
		s.logger.Warn("list epics to consolidate failed", "err", err)
		return
	}
	for _, e := range epics {
		if err := s.Process(ctx, e); err != nil {
			s.logger.Warn("consolidate an epic failed", "epic_id", e, "err", err)
		}
	}
}

// Process merges the default branch's new heads and the epic's pending fan-ins whose work
// the hub has, then starts its final gate when everything is in.
func (s *Service) Process(ctx context.Context, epicID string) error {
	unlock := s.lock("epic:" + epicID)
	epic, err := s.work.Issue(ctx, epicID)
	if err != nil {
		unlock()
		return err
	}
	s.syncAll(ctx, epic, "")
	merges, err := s.store.Merges(ctx, epicID)
	if err != nil {
		unlock()
		return err
	}
	for _, m := range merges {
		if m.State != MergePending {
			continue
		}
		if err := s.fanIn(ctx, epic, m, merges); err != nil {
			s.logger.Warn("merge a child into its epic failed", "epic", epic.SID, "issue", m.IssueSID, "repo", m.Repo, "err", err)
		}
	}
	ready := s.readyForFinal(ctx, epic)
	unlock()
	if ready {
		s.bg.Go(func(ctx context.Context) { s.final(ctx, epic.ID) })
	}
	return nil
}

// fanIn merges one child's work of one repo into the integration branch.
func (s *Service) fanIn(ctx context.Context, epic Issue, m Merge, all []Merge) error {
	chats, err := s.work.Chats(ctx, m.IssueID)
	if err != nil {
		return err
	}
	states, pending, err := s.snaps.Latest(ctx, chats)
	if err != nil {
		return err
	}
	if pending {
		return nil // the child's latest turn is not on the hub yet: its snapshot retries
	}
	var st *snapshot.RepoState
	for i := range states {
		if states[i].RepoID == m.RepoID {
			st = &states[i]
		}
	}
	fail := func(why string) error {
		m.State, m.Error, m.UpdatedAt = MergeFailed, why, s.now().UTC()
		s.broadcast(protocol.FleetKindEpicMerge, m)
		return s.store.PutMerge(ctx, m)
	}
	if st == nil {
		return fail("the hub has no snapshot of the child's work in " + m.Repo)
	}
	defer s.lock("shadow:" + m.RepoID)()
	dir, err := s.shadows.Shadow(ctx, m.RepoID)
	if err != nil {
		return err
	}
	head := st.Head
	if st.Dirty() {
		// What the run left uncommitted is committed on the hub, as delivery would have.
		msg := s.work.CommitMessage(ctx, m.IssueID, m.RepoID, "Work of "+m.IssueSID+" left uncommitted")
		if head, err = gitutil.CommitOfTree(ctx, dir, st.Commit, st.Head, msg); err != nil {
			return fail("commit the child's uncommitted work: " + err.Error())
		}
	}
	br, err := s.store.Branch(ctx, epic.ID, m.RepoID)
	switch {
	case errors.Is(err, ErrNotFound):
		base := cmp.Or(st.Base, st.Head)
		br = Branch{EpicID: epic.ID, EpicSID: epic.SID, ProjectID: epic.ProjectID, RepoID: m.RepoID, Repo: m.Repo,
			Name: IntegrationBranch(epic.SID), Base: base}
	case err != nil:
		return err
	}
	msg := s.work.CommitMessage(ctx, m.IssueID, m.RepoID, "Merge "+m.IssueSID+" into epic "+epic.SID)
	res, merr := gitutil.MergeIntoTip(ctx, dir, cmp.Or(br.Tip, br.Base), head, msg)
	now := s.now().UTC()
	if errors.Is(merr, gitutil.ErrMergeConflict) {
		child, err := s.work.Issue(ctx, m.IssueID)
		if err != nil {
			return err
		}
		m.State, m.Head, m.Files, m.UpdatedAt = MergeConflict, head, res.Conflicts, now
		repo := RepoRef{ID: m.RepoID, Name: m.Repo}
		if repos, err := s.work.Repos(ctx, m.IssueID); err == nil {
			for _, r := range repos {
				if r.ID == m.RepoID {
					repo = r
				}
			}
		}
		fix, err := s.work.OpenResolution(ctx, Resolution{Epic: epic, Child: child, Repo: repo, Files: res.Conflicts, Tip: br.Tip, Head: head})
		if err != nil {
			return fail("open the conflict-resolution issue: " + err.Error())
		}
		m.Resolution = fix.ID
		s.work.Note(ctx, epic.ID, fmt.Sprintf("Merging %s into %s conflicts in %s: %s resolves it.", child.Ref, br.Name,
			strings.Join(res.Conflicts, ", "), fix.Ref))
		s.broadcast(protocol.FleetKindEpicMerge, m)
		return s.store.PutMerge(ctx, m)
	}
	if merr != nil {
		return fail(merr.Error())
	}
	if err := gitutil.SetBranch(ctx, dir, br.Name, res.Commit, br.Tip); err != nil {
		return fail("move " + br.Name + ": " + err.Error())
	}
	br.Tip, br.UpdatedAt = res.Commit, now
	// A resolution issue's work may hold the default branch's head it resolved.
	if err := s.resolveSyncs(ctx, epic.ID, m.IssueID, m.RepoID, dir, &br); err != nil {
		return err
	}
	if err := s.store.PutBranch(ctx, br); err != nil {
		return err
	}
	m.State, m.Head, m.Commit, m.Error, m.Files, m.UpdatedAt = MergeMerged, head, res.Commit, "", nil, now
	if err := s.store.PutMerge(ctx, m); err != nil {
		return err
	}
	s.broadcast(protocol.FleetKindEpicMerge, m)
	// A resolution issue's work holds the merge it resolved.
	for _, other := range all {
		if other.Resolution == m.IssueID && other.RepoID == m.RepoID && other.State == MergeConflict {
			other.State, other.UpdatedAt = MergeResolved, now
			if err := s.store.PutMerge(ctx, other); err != nil {
				return err
			}
			s.broadcast(protocol.FleetKindEpicMerge, other)
		}
	}
	s.logger.Info("merged a child into its epic's integration branch", "epic", epic.SID, "issue", m.IssueSID, "repo", m.Repo,
		"tip", res.Commit, "fast_forward", res.FastForward)
	return nil
}

func (s *Service) broadcast(kind protocol.FleetKind, item any) {
	if s.updates != nil {
		s.updates.Broadcast(kind, item)
	}
}

// --- the final gate and the one delivery ----------------------------------------------------

// readyForFinal reports whether the epic's final gate should start: every child in review
// or done, every fan-in merged or resolved (at least one), and no gate run or passed yet.
func (s *Service) readyForFinal(ctx context.Context, epic Issue) bool {
	if f, err := s.store.Final(ctx, epic.ID); err == nil && f.State != "" {
		return false // running, failed (RetryGate) or passed
	}
	children, err := s.work.Children(ctx, epic.ID)
	if err != nil || len(children) == 0 {
		return false
	}
	for _, c := range children {
		if !c.Settled() {
			return false
		}
	}
	merges, err := s.store.Merges(ctx, epic.ID)
	if err != nil {
		return false
	}
	merged := 0
	for _, m := range merges {
		switch m.State {
		case MergeMerged:
			merged++
		case MergeResolved:
		case MergePending, MergeConflict, MergeFailed:
			return false
		}
	}
	return merged > 0 && !s.syncConflict(ctx, epic.ID)
}

// syncConflict reports whether a default branch head's merge into the epic's integration
// branch waits for its resolution issue.
func (s *Service) syncConflict(ctx context.Context, epicID string) bool {
	syncs, err := s.store.Syncs(ctx, epicID)
	if err != nil {
		return true
	}
	for _, sy := range syncs {
		switch sy.State {
		case SyncConflict:
			return true
		case SyncPending, SyncMerged, SyncResolved, SyncFailed, SyncSuperseded:
		}
	}
	return false
}

// Busy reports whether the epic's integration has work under way that will make more
// work (so autopilot does not call its project finished): a settled child whose work is
// not merged yet, a conflict being resolved, or its final gate due or running. A failed
// gate waits for a person.
func (s *Service) Busy(ctx context.Context, epicID string) bool {
	if !s.works() {
		return false
	}
	if f, err := s.store.Final(ctx, epicID); err == nil && f.State != "" {
		return f.State == FinalGating
	}
	children, err := s.work.Children(ctx, epicID)
	if err != nil {
		return false
	}
	merges, err := s.store.Merges(ctx, epicID)
	if err != nil {
		return false
	}
	if s.syncConflict(ctx, epicID) {
		return true
	}
	in := map[string]bool{}
	for _, m := range merges {
		switch m.State {
		case MergePending, MergeConflict:
			return true
		case MergeMerged, MergeResolved:
			in[m.IssueID] = true
		case MergeFailed:
		}
	}
	settled := 0
	for _, c := range children {
		if !c.Settled() {
			continue
		}
		settled++
		if !in[c.ID] {
			return true // reached review: its fan-in is on its way
		}
	}
	return settled > 0 && settled == len(children) // the final gate is due
}

// RetryGate runs a failed final gate again.
func (s *Service) RetryGate(ctx context.Context, epicRef string) (Final, error) {
	epic, err := s.work.Issue(ctx, epicRef)
	if err != nil {
		return Final{}, err
	}
	f, err := s.store.Final(ctx, epic.ID)
	if err != nil || f.State != FinalGateFailed {
		return Final{}, fmt.Errorf("%w: epic %s has no failed gate", ErrConflict, epic.SID)
	}
	f.State, f.UpdatedAt = "", s.now().UTC()
	if err := s.store.PutFinal(ctx, f); err != nil {
		return Final{}, err
	}
	if !s.readyForFinal(ctx, epic) {
		return f, fmt.Errorf("%w: epic %s's children are not all merged", ErrConflict, epic.SID)
	}
	s.bg.Go(func(ctx context.Context) { s.final(ctx, epic.ID) })
	return f, nil
}

// final restores the integration branch on a machine, runs the repos' gate there and, when
// it passes, hands the epic to delivery: one delivery task, the epic in review.
func (s *Service) final(ctx context.Context, epicID string) {
	unlock := s.lock("final:" + epicID)
	defer unlock()
	epic, err := s.work.Issue(ctx, epicID)
	if err != nil || !s.readyForFinal(ctx, epic) {
		return
	}
	// The gate tests the epic on top of the default branch as it is now.
	s.syncBeforeGate(ctx, epic)
	if !s.readyForFinal(ctx, epic) {
		return // the default branch's head conflicts: its resolution issue comes first
	}
	f := Final{EpicID: epic.ID, ProjectID: epic.ProjectID, State: FinalGating, UpdatedAt: s.now().UTC()}
	failed := func(why string) {
		f.State, f.Error, f.UpdatedAt = FinalGateFailed, why, s.now().UTC()
		s.putFinal(ctx, f)
		s.work.Note(ctx, epic.ID, "The integration branch's gate could not run: "+why)
	}
	var prefer []string
	if merges, err := s.store.Merges(ctx, epic.ID); err == nil {
		for i := len(merges) - 1; i >= 0; i-- {
			prefer = append(prefer, merges[i].IssueID)
		}
	}
	machine, err := s.work.Machine(ctx, epic, prefer)
	if err != nil {
		failed(err.Error())
		return
	}
	f.MachineID = machine
	s.putFinal(ctx, f)
	pipelines := map[string]string{}
	if repos, err := s.work.Repos(ctx, epic.ID); err == nil {
		for _, r := range repos {
			pipelines[r.ID] = r.Pipeline
		}
	}
	for round := 1; ; round++ {
		branches, err := s.store.Branches(ctx, epic.ID)
		if err != nil || len(branches) == 0 {
			return
		}
		place := snapshot.PlaceRequest{Machine: machine, Dir: epic.SID}
		for _, b := range branches {
			place.Repos = append(place.Repos, snapshot.PlaceRepo{RepoID: b.RepoID, Repo: b.Repo, Target: b.Tip, Base: b.Base, Branch: b.Name})
		}
		placed, err := s.snaps.Place(ctx, place)
		if err != nil {
			failed("restore the integration branch: " + err.Error())
			return
		}
		gate := protocol.PipelineGate{OpID: ids.UUID(), Dir: pathutil.ParentOf(placed[0].Path), VerifyCmd: epic.VerifyCmd}
		var out []Placed
		for i, p := range placed {
			b := branches[i]
			gate.Repos = append(gate.Repos, protocol.PipelineGateRepo{Repo: b.Repo, Checkout: p.Path, Base: b.Base, Pipeline: pipelines[b.RepoID]})
			out = append(out, Placed{RepoID: b.RepoID, Repo: b.Repo, Path: p.Path, Source: p.Source, Base: b.Base, Branch: b.Name})
		}
		res, err := s.runGate(ctx, machine, gate)
		if err != nil {
			failed(err.Error())
			return
		}
		if !res.Passed {
			f.State, f.FailedStep, f.Output, f.Error, f.UpdatedAt = FinalGateFailed, res.FailedStep, res.Output, res.Error, s.now().UTC()
			s.putFinal(ctx, f)
			s.work.Note(ctx, epic.ID, fmt.Sprintf("The integration branch's gate failed at %s (exit %d); fix it in a child issue, then retry the gate.",
				cmp.Or(res.FailedStep, "its start"), res.Exit))
			return
		}
		if s.syncConflict(ctx, epic.ID) {
			// The default branch moved while the gate ran, and conflicts: the gate runs
			// again once its resolution issue is merged.
			f.State, f.UpdatedAt = "", s.now().UTC()
			s.putFinal(ctx, f)
			return
		}
		if now, err := s.store.Branches(ctx, epic.ID); err == nil && tipsMoved(branches, now) && round < maxGateRounds {
			s.logger.Info("the default branch moved while an epic's gate ran; gating the new tip", "epic", epic.SID, "round", round)
			continue
		}
		taskID, err := s.work.Deliver(ctx, Delivery{Epic: epic, Machine: machine, Repos: out})
		if err != nil {
			failed("hand the epic to delivery: " + err.Error())
			return
		}
		f.State, f.TaskID, f.UpdatedAt = FinalReview, taskID, s.now().UTC()
		s.putFinal(ctx, f)
		s.work.Note(ctx, epic.ID, fmt.Sprintf("The integration branch passed its gate on %d repo(s); approve the epic's delivery to push it once.", len(out)))
		s.logger.Info("epic ready for its one delivery", "epic", epic.SID, "machine", machine, "task_id", taskID)
		return
	}
}

// maxGateRounds bounds the final gate's runs when the default branch keeps moving under
// it: the last round's tip is delivered (its delivery merges the default branch as any
// delivery does).
const maxGateRounds = 3

// tipsMoved reports whether an integration branch moved between before and after.
func tipsMoved(before, after []Branch) bool {
	if len(before) != len(after) {
		return true
	}
	for i := range before {
		if before[i].RepoID != after[i].RepoID || before[i].Tip != after[i].Tip {
			return true
		}
	}
	return false
}

// syncBeforeGate brings the default branch's newest heads into the integration branch
// before the final gate: a head the shadow repo lacks is fetched now (the gate waits for
// it), then every pending sync is merged.
func (s *Service) syncBeforeGate(ctx context.Context, epic Issue) {
	syncs, err := s.store.Syncs(ctx, epic.ID)
	if err != nil {
		return
	}
	for _, sy := range syncs {
		if sy.State != SyncPending {
			continue
		}
		dir, err := s.shadows.Shadow(ctx, sy.RepoID)
		if err != nil {
			continue
		}
		if have, err := gitutil.HaveObjects(ctx, dir, []string{sy.Head}); err == nil && len(have) == 0 {
			s.fetchHead(ctx, epic.ID, sy)
		}
	}
	unlock := s.lock("epic:" + epic.ID)
	s.syncAll(ctx, epic, "")
	unlock()
}

func (s *Service) putFinal(ctx context.Context, f Final) {
	if err := s.store.PutFinal(ctx, f); err != nil {
		s.logger.Warn("record an epic's final gate failed", "epic_id", f.EpicID, "err", err)
	}
	s.broadcast(protocol.FleetKindEpicFinal, f)
}

// runGate sends the gate to machine and waits for its answer.
func (s *Service) runGate(ctx context.Context, machine string, g protocol.PipelineGate) (protocol.PipelineGated, error) {
	op := &gateOp{machine: machine, done: make(chan protocol.PipelineGated, 1)}
	s.mu.Lock()
	s.gates[g.OpID] = op
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.gates, g.OpID)
		s.mu.Unlock()
	}()
	if err := s.fleet.Send(machine, protocol.MsgPipelineGate, g); err != nil {
		return protocol.PipelineGated{}, fmt.Errorf("send the gate to %s: %w", machine, err)
	}
	wait, cancel := context.WithTimeout(ctx, s.cfg.GateTimeout)
	defer cancel()
	select {
	case res := <-op.done:
		if res.Error != "" && !res.Passed && res.FailedStep == "" {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-wait.Done():
		return protocol.PipelineGated{}, fmt.Errorf("the gate on %s did not answer: %w", machine, wait.Err())
	}
}

func (s *Service) onGated(_ context.Context, from fleet.Link, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.PipelineGated](env)
	if err != nil {
		return
	}
	s.mu.Lock()
	op := s.gates[p.OpID]
	s.mu.Unlock()
	if op == nil || op.machine != from.Machine {
		return
	}
	select {
	case op.done <- p:
	default:
	}
}

// --- views and retention -----------------------------------------------------------------

// View is an epic's integration: its branch per repo, every child's fan-in, the default
// branch's heads merged in, and its final gate and delivery.
type View struct {
	EpicID   string      `json:"epic_id"`
	EpicSID  string      `json:"epic_sid"`
	Branch   string      `json:"branch"`
	Repos    []Branch    `json:"repos"`
	Merges   []Merge     `json:"merges"`
	Syncs    []Sync      `json:"syncs"`
	Children []ChildView `json:"children"`
	Final    *Final      `json:"final,omitzero"`
}

// ChildView is a child issue as the view lists it.
type ChildView struct {
	IssueID string `json:"issue_id"`
	SID     string `json:"sid"`
	Ref     string `json:"ref"`
	Title   string `json:"title"`
	Status  string `json:"status"`
}

// Get is the epic's integration view.
func (s *Service) Get(ctx context.Context, epicRef string) (View, error) {
	epic, err := s.work.Issue(ctx, epicRef)
	if err != nil {
		return View{}, err
	}
	if epic.Kind != "epic" {
		return View{}, fmt.Errorf("%w: %s is not an epic", ErrInvalid, epic.Ref)
	}
	v := View{EpicID: epic.ID, EpicSID: epic.SID, Branch: IntegrationBranch(epic.SID), Repos: []Branch{}, Merges: []Merge{}, Syncs: []Sync{},
		Children: []ChildView{}}
	if v.Repos, err = s.store.Branches(ctx, epic.ID); err != nil {
		return View{}, err
	}
	if v.Merges, err = s.store.Merges(ctx, epic.ID); err != nil {
		return View{}, err
	}
	if v.Syncs, err = s.store.Syncs(ctx, epic.ID); err != nil {
		return View{}, err
	}
	children, err := s.work.Children(ctx, epic.ID)
	if err != nil {
		return View{}, err
	}
	for _, c := range children {
		v.Children = append(v.Children, ChildView{IssueID: c.ID, SID: c.SID, Ref: c.Ref, Title: c.Title, Status: c.Status})
	}
	if f, err := s.store.Final(ctx, epic.ID); err == nil && f.State != "" {
		v.Final = &f
	}
	return v, nil
}

// OnProjectDeleted forgets a deleted project's epics.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	return s.store.DeleteProject(ctx, ev.ProjectID)
}

// OnRepoDeleted forgets a deleted repo's integration branches (its shadow repo goes with
// the snapshot domain's retention).
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	return s.store.DeleteRepo(ctx, ev.RepoID)
}
