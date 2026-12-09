package tracker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/ratelimit"
	"github.com/BryanSant/syre/internal/store"
)

// deletedVersion marks the ref of an item the tracker deleted (a tombstone).
const deletedVersion = "deleted"

// Factory builds the adapter for a tracker row (its Kind and ConfigJSON).
type Factory func(ctx context.Context, t store.Tracker) (Tracker, error)

// Syncer runs pull-then-push cycles for every enabled tracker.
type Syncer struct {
	Store     store.Store
	Factories map[string]Factory
	Logger    *slog.Logger
	// Interval between cycles (default 30s). Kick runs a cycle sooner.
	Interval time.Duration
	// OnIssue is called for every issue the syncer creates or changes (broadcasts).
	OnIssue func(store.Issue)
	// Now is the clock (tests).
	Now func() time.Time

	mu       sync.Mutex
	adapters map[string]Tracker
	kick     chan struct{}
	// held are trackers whose API asked to wait (rate limits), until when.
	held map[string]time.Time
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Syncer) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Kick asks for a cycle soon (e.g. after Syre changed an issue).
func (s *Syncer) Kick() {
	s.mu.Lock()
	if s.kick == nil {
		s.kick = make(chan struct{}, 1)
	}
	ch := s.kick
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Run cycles until ctx ends.
func (s *Syncer) Run(ctx context.Context) {
	interval := s.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	s.mu.Lock()
	if s.kick == nil {
		s.kick = make(chan struct{}, 1)
	}
	kick := s.kick
	s.mu.Unlock()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
			// Debounce bursts of issue changes into one cycle.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		s.SyncAll(ctx)
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(interval)
	}
}

// SyncAll runs one cycle for every enabled tracker.
func (s *Syncer) SyncAll(ctx context.Context) {
	trackers, err := s.Store.ListTrackers(ctx, "")
	if err != nil {
		s.logger().Warn("list trackers failed", "err", err)
		return
	}
	for _, t := range trackers {
		if !t.Enabled || ctx.Err() != nil || s.heldUntil(t.ID).After(s.now()) {
			continue
		}
		if err := s.SyncOne(ctx, t); err != nil {
			s.logger().Warn("tracker sync failed", "tracker", t.ID, "kind", t.Kind, "err", err)
		}
	}
}

// heldUntil is when a tracker whose API asked to wait may be asked again (zero: now).
func (s *Syncer) heldUntil(trackerID string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[trackerID]
}

// hold records a rate limit's end for a tracker (cleared by a cycle that got through).
func (s *Syncer) hold(trackerID string, err error) {
	var rl *ratelimit.Error
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[string]time.Time{}
	}
	if errors.As(err, &rl) {
		s.held[trackerID] = rl.Until
		return
	}
	delete(s.held, trackerID)
}

func (s *Syncer) adapter(ctx context.Context, t store.Tracker) (Tracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.adapters == nil {
		s.adapters = map[string]Tracker{}
	}
	if a, ok := s.adapters[t.ID]; ok {
		return a, nil
	}
	f, ok := s.Factories[t.Kind]
	if !ok {
		return nil, fmt.Errorf("no adapter for tracker kind %q", t.Kind)
	}
	a, err := f(ctx, t)
	if err != nil {
		return nil, err
	}
	s.adapters[t.ID] = a
	return a, nil
}

// Forget drops a cached adapter (after its tracker row changed or was deleted).
func (s *Syncer) Forget(trackerID string) {
	s.mu.Lock()
	delete(s.adapters, trackerID)
	s.mu.Unlock()
}

// SyncOne pulls then pushes one tracker and records the outcome on its row.
func (s *Syncer) SyncOne(ctx context.Context, t store.Tracker) error {
	a, err := s.adapter(ctx, t)
	if err == nil {
		err = s.pull(ctx, &t, a)
		// Items that failed to apply leave the rest of the cycle to run.
		var partial *partialPullError
		if err == nil || errors.As(err, &partial) {
			err = errors.Join(err, s.push(ctx, &t, a))
		}
	}
	// A rate limit holds the tracker's cycles until it ends (SyncAll skips it); a person's
	// sync now (REST) still asks and reports the limit.
	s.hold(t.ID, err)
	t.LastError = ""
	if err != nil {
		t.LastError = err.Error()
	}
	if uerr := s.Store.UpdateTracker(ctx, t); uerr != nil && err == nil {
		err = uerr
	}
	return err
}

func (s *Syncer) pull(ctx context.Context, t *store.Tracker, a Tracker) error {
	items, next, err := a.Pull(ctx, t.Cursor)
	if err != nil {
		return fmt.Errorf("pull: %w", err)
	}
	caps := a.Capabilities()
	byExt := map[string]store.Issue{}
	var failed []string
	for _, it := range items {
		tk, err := s.applyPulled(ctx, t, it, caps)
		if err != nil {
			s.logger().Warn("apply pulled item failed", "tracker", t.ID, "external_id", it.ExternalID, "err", err)
			failed = append(failed, it.ExternalID+": "+err.Error())
			continue
		}
		if tk.ID != "" {
			byExt[it.ExternalID] = tk
		}
	}
	// Second pass: parent and blocked_by reference other items by external ID.
	for _, it := range items {
		tk, ok := byExt[it.ExternalID]
		if !ok || it.Deleted {
			continue
		}
		if caps.Hierarchy && it.ParentExternalID != "" {
			if parent, err := s.lookup(ctx, t.ID, it.ParentExternalID, byExt); err == nil && parent.ID != tk.ParentID {
				tk.ParentID = parent.ID
				if updated, err := s.Store.UpdateIssue(ctx, tk); err == nil {
					s.markSynced(ctx, t.ID, it, updated)
					s.emit(updated)
				}
			}
		}
		if caps.DAG {
			for _, ext := range it.BlockedBy {
				if blk, err := s.lookup(ctx, t.ID, ext, byExt); err == nil {
					if err := s.Store.AddIssueEdge(ctx, tk.ID, blk.ID); err != nil && !errors.Is(err, store.ErrCycle) {
						s.logger().Warn("add pulled edge failed", "issue", tk.ID, "blocked_by", blk.ID, "err", err)
					}
				}
			}
		}
	}
	t.LastPullAt = s.now()
	if len(failed) > 0 {
		// The cursor stays put so the failed items are pulled again next cycle (the
		// applied ones match their stored version and are skipped).
		return &partialPullError{failed: failed}
	}
	t.Cursor = next
	return nil
}

// partialPullError is a pull that applied some items but not all.
type partialPullError struct{ failed []string }

func (e *partialPullError) Error() string { return "pull: " + strings.Join(e.failed, "; ") }

func (s *Syncer) lookup(ctx context.Context, trackerID, ext string, byExt map[string]store.Issue) (store.Issue, error) {
	if tk, ok := byExt[ext]; ok {
		return tk, nil
	}
	return s.Store.IssueByExternalRef(ctx, trackerID, ext)
}

// applyPulled creates or updates the issue for one pulled item.
func (s *Syncer) applyPulled(ctx context.Context, t *store.Tracker, it Item, caps Caps) (store.Issue, error) {
	existing, err := s.Store.IssueByExternalRef(ctx, t.ID, it.ExternalID)
	if errors.Is(err, store.ErrNotFound) {
		if it.Deleted {
			return store.Issue{}, nil
		}
		status := it.Status
		if !store.ValidIssueStatus(status) {
			status = store.IssueStatusBacklog
		}
		kind := it.Kind
		if !store.ValidIssueKind(kind) {
			kind = store.IssueKindFeature
		}
		created, err := s.Store.CreateIssue(ctx, store.Issue{
			ProjectID: t.ProjectID, Kind: kind, Title: it.Title, Body: it.Body,
			Acceptance: it.Acceptance, Labels: it.Labels, Priority: it.Priority, Status: status,
		})
		if err != nil {
			return store.Issue{}, err
		}
		s.markSynced(ctx, t.ID, it, created)
		s.emit(created)
		return created, nil
	}
	if err != nil {
		return store.Issue{}, err
	}
	if it.Deleted {
		// The tracker deleted it: cancel it unless Syre is working it, and keep the ref as
		// a tombstone so the issue is never pushed back as a new item.
		tk := existing
		if !syreActive(existing) && existing.Status != store.IssueStatusDone {
			existing.Status = store.IssueStatusCanceled
			if updated, err := s.Store.UpdateIssue(ctx, existing); err == nil {
				tk = updated
				s.emit(updated)
			}
		}
		it.Version = deletedVersion
		s.markSynced(ctx, t.ID, it, tk)
		return tk, nil
	}
	ref, linked := s.refFor(ctx, t.ID, existing.ID)
	// The tracker hasn't changed since our last pull or push (typically the echo of our
	// own push): nothing to apply.
	if linked && it.Version != "" && it.Version == ref.Version {
		return existing, nil
	}
	dirty := !linked || existing.UpdatedAt.After(ref.SyncedAt)
	// Syre's unpushed change wins over the tracker's status; the push sends it.
	merged, changed := mergePulled(existing, it, caps, dirty)
	if !changed {
		if !dirty {
			s.markSynced(ctx, t.ID, it, existing)
		}
		return existing, nil
	}
	updated, err := s.Store.UpdateIssue(ctx, merged)
	if err != nil {
		return store.Issue{}, err
	}
	if dirty {
		// Syre has unpushed changes: record the new version but keep the ref dirty.
		s.putRef(ctx, t.ID, updated.ID, it, time.Time{}, true)
	} else {
		s.markSynced(ctx, t.ID, it, updated)
	}
	s.emit(updated)
	return updated, nil
}

func (s *Syncer) refFor(ctx context.Context, trackerID, issueID string) (store.ExternalRef, bool) {
	refs, err := s.Store.ListExternalRefs(ctx, issueID)
	if err != nil {
		return store.ExternalRef{}, false
	}
	for _, r := range refs {
		if r.Tracker == trackerID {
			return r, true
		}
	}
	return store.ExternalRef{}, false
}

func (s *Syncer) markSynced(ctx context.Context, trackerID string, it Item, tk store.Issue) {
	s.putRef(ctx, trackerID, tk.ID, it, tk.UpdatedAt, false)
}

func (s *Syncer) putRef(ctx context.Context, trackerID, issueID string, it Item, synced time.Time, keepSynced bool) {
	ref := store.ExternalRef{IssueID: issueID, Tracker: trackerID, ExternalID: it.ExternalID, URL: it.URL, Version: it.Version, SyncedAt: synced}
	old, had := s.refFor(ctx, trackerID, issueID)
	if keepSynced && had {
		ref.SyncedAt = old.SyncedAt
	}
	if err := s.Store.PutExternalRef(ctx, ref); err != nil {
		s.logger().Warn("put external ref failed", "issue", issueID, "tracker", trackerID, "err", err)
		return
	}
	// A new or renamed ref changes the ID people see (SYR-0Q9FS): tell the UI.
	if !had || old.ExternalID != ref.ExternalID || old.URL != ref.URL {
		s.emit(store.Issue{ID: issueID})
	}
}

// emit broadcasts tk as the store has it now, so its display ID and primary ref are
// current even when tk was read before its ref was written.
func (s *Syncer) emit(tk store.Issue) {
	if s.OnIssue == nil {
		return
	}
	if fresh, err := s.Store.GetIssue(context.Background(), tk.ID); err == nil {
		tk = fresh
	} else if tk.SID == "" {
		return
	}
	s.OnIssue(tk)
}

// push sends issues Syre created or changed since their last sync. Containers go first
// so the tracker knows parents before children.
func (s *Syncer) push(ctx context.Context, t *store.Tracker, a Tracker) error {
	issues, err := s.Store.ListIssues(ctx, store.IssueFilter{ProjectID: t.ProjectID})
	if err != nil {
		return err
	}
	refs, err := s.Store.ListExternalRefsByTracker(ctx, t.ID)
	if err != nil {
		return err
	}
	extOf := map[string]store.ExternalRef{}
	for _, r := range refs {
		extOf[r.IssueID] = r
	}
	caps := a.Capabilities()
	rank := func(tk store.Issue) int {
		switch tk.Kind {
		case store.IssueKindInitiative:
			return 0
		case store.IssueKindEpic:
			return 1
		case store.IssueKindFeature, store.IssueKindBug, store.IssueKindChore, store.IssueKindSpike:
			return 2
		}
		return 2
	}
	slices.SortStableFunc(issues, func(x, y store.Issue) int { return rank(x) - rank(y) })

	// Push one rank at a time so children can name parents created in this cycle.
	for r := 0; r <= 2; r++ {
		var batch []PushItem
		byIssue := map[string]store.Issue{}
		for _, tk := range issues {
			if rank(tk) != r {
				continue
			}
			ref, linked := extOf[tk.ID]
			if linked && (ref.Version == deletedVersion || !tk.UpdatedAt.After(ref.SyncedAt)) {
				continue
			}
			parentExt := ""
			if caps.Hierarchy && tk.ParentID != "" {
				parentExt = extOf[tk.ParentID].ExternalID
			}
			var blockedExt []string
			if caps.DAG {
				edges, _ := s.Store.ListIssueEdges(ctx, tk.ID)
				for _, e := range edges {
					if ext := extOf[e.BlockedByID].ExternalID; ext != "" {
						blockedExt = append(blockedExt, ext)
					}
				}
			}
			it := ItemFromIssue(tk, parentExt, blockedExt)
			if !caps.Claims {
				it.Claim = nil
			}
			batch = append(batch, PushItem{IssueID: tk.ID, ExternalID: ref.ExternalID, Item: it})
			byIssue[tk.ID] = tk
		}
		if len(batch) == 0 {
			continue
		}
		results, err := a.Push(ctx, batch)
		if err != nil {
			return fmt.Errorf("push: %w", err)
		}
		var failed []string
		for _, res := range results {
			tk, ok := byIssue[res.IssueID]
			if !ok {
				continue
			}
			if res.Err != nil {
				failed = append(failed, tk.SID+": "+res.Err.Error())
				// The tracker created the issue before the error: keep its ID, unsynced, so
				// the next cycle edits that issue instead of creating another.
				if _, linked := extOf[tk.ID]; !linked && res.ExternalID != "" {
					ref := store.ExternalRef{IssueID: tk.ID, Tracker: t.ID, ExternalID: res.ExternalID, URL: res.URL}
					if err := s.Store.PutExternalRef(ctx, ref); err != nil {
						failed = append(failed, tk.SID+": "+err.Error())
						continue
					}
					extOf[tk.ID] = ref
				}
				continue
			}
			ref := store.ExternalRef{IssueID: tk.ID, Tracker: t.ID, ExternalID: res.ExternalID, URL: res.URL, Version: res.Version, SyncedAt: tk.UpdatedAt}
			if err := s.Store.PutExternalRef(ctx, ref); err != nil {
				failed = append(failed, tk.SID+": "+err.Error())
				continue
			}
			if prev, ok := extOf[tk.ID]; !ok || prev.ExternalID != ref.ExternalID || prev.URL != ref.URL {
				s.emit(tk) // a newly pushed issue now has its tracker's ID (SYR-0Q9FS)
			}
			extOf[tk.ID] = ref
		}
		if len(failed) > 0 {
			t.LastPushAt = s.now()
			return fmt.Errorf("push: %s", strings.Join(failed, "; "))
		}
	}
	t.LastPushAt = s.now()
	return nil
}
