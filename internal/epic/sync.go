package epic

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// Keeping an open epic's integration branch current with its repo's default branch: when
// the default branch moves (a delivery landed: MergeLanded; a push or a poll saw it move:
// githost.RefsUpdated), its new head is merged into the integration branch on the hub, in
// a temporary worktree of the shadow repo, as a child's fan-in is. A merge, not a rebase:
// children already started from the branch's earlier tips and their fan-ins merge into
// it, so its history must not be rewritten under them. A conflict opens a resolution
// issue under the epic, whose checkout starts with the head merged in and the conflicts
// left. Children dispatched after start from the new tip (StartFor), and the final gate
// runs on top of the default branch as it is when the gate starts.

// headPin keeps the default branch's head an epic merges in the shadow repo (a conflict's
// resolution starts from it).
func headPin(epicSID string) string { return "refs/syre/epic/" + epicSID + "/default" }

// isDefault reports whether branch is the repo's default branch (deliveryDefault: the
// default the event names, for a repo that names none). Syre's own branches never are.
func isDefault(repo RepoRef, branch, eventDefault string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "syre/") {
		return false
	}
	def := strings.TrimSpace(repo.DefaultBranch)
	if def == "" {
		def = strings.TrimSpace(eventDefault)
	}
	return branch == def
}

// OnMergeLanded brings a delivery's merge into the default branch into every open epic
// that integrates the repo (subscriber epic.follow-delivered-default). A merge whose
// commit the forge did not name is left to the push (RefsUpdated) that follows it.
func (s *Service) OnMergeLanded(ctx context.Context, _ events.Meta, ev events.MergeLanded) error {
	if !s.works() || ev.RepoID == "" || !gitutil.ValidObjectName(ev.SHA) {
		return nil
	}
	repo, err := s.work.Repo(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !isDefault(repo, ev.Branch, ev.DeliveryDefault) {
		return nil
	}
	return s.defaultMoved(ctx, repo, ev.Branch, ev.SHA, ev.IssueID)
}

// OnRefsUpdated brings a push to the default branch (a hosted repo's, or one a poll saw on
// an external remote) into every open epic that integrates the repo (subscriber
// epic.follow-pushed-default).
func (s *Service) OnRefsUpdated(ctx context.Context, _ events.Meta, ev githost.RefsUpdated) error {
	if !s.works() || ev.RepoID == "" {
		return nil
	}
	repo, err := s.work.Repo(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, c := range ev.Changes {
		branch := c.Branch()
		if !gitutil.ValidObjectName(c.New) || !isDefault(repo, branch, ev.DefaultBranch) {
			continue
		}
		if err := s.defaultMoved(ctx, repo, branch, c.New, ""); err != nil {
			return err
		}
	}
	return nil
}

// defaultMoved queues head (the default branch's new head) for every open epic with an
// integration branch in the repo, and merges it. An epic whose own delivery moved the
// branch (delivered), and one in review (its delivery merges the branch as any delivery
// does), are left alone. Idempotent: a head queued already is the same sync.
func (s *Service) defaultMoved(ctx context.Context, repo RepoRef, branch, head, delivered string) error {
	branches, err := s.store.RepoBranches(ctx, repo.ID)
	if err != nil {
		return err
	}
	for _, br := range branches {
		if br.EpicID == delivered {
			continue
		}
		ep, err := s.work.Issue(ctx, br.EpicID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !ep.Open() || ep.Status == StatusReview || s.inReview(ctx, ep.ID) {
			continue
		}
		now := s.now().UTC()
		if _, err := s.store.QueueSync(ctx, Sync{ID: ids.UUID(), EpicID: ep.ID, ProjectID: ep.ProjectID, RepoID: repo.ID, Repo: repo.Name,
			Branch: branch, Head: head, State: SyncPending, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := s.Process(ctx, ep.ID); err != nil {
			return err
		}
	}
	return nil
}

// inReview reports whether the epic's final gate passed: its delivery task holds the
// integration branch as the gate saw it.
func (s *Service) inReview(ctx context.Context, epicID string) bool {
	f, err := s.store.Final(ctx, epicID)
	return err == nil && f.State == FinalReview
}

// errNeedFetch: the shadow repo lacks a sync's head; it is fetched from a machine first.
var errNeedFetch = errors.New("the head is not in the shadow repo")

// syncAll merges the epic's pending syncs whose heads the shadow repo has (repo "": every
// repo's) and starts the fetch of the others. Callers hold the epic's lock.
func (s *Service) syncAll(ctx context.Context, epic Issue, repoID string) {
	if s.inReview(ctx, epic.ID) {
		return
	}
	syncs, err := s.store.Syncs(ctx, epic.ID)
	if err != nil {
		s.logger.Warn("list an epic's syncs failed", "epic", epic.SID, "err", err)
		return
	}
	for _, sy := range syncs {
		if sy.State != SyncPending || (repoID != "" && sy.RepoID != repoID) {
			continue
		}
		switch err := s.syncOne(ctx, epic, sy); {
		case errors.Is(err, errNeedFetch):
			s.fetchLater(epic.ID, sy)
		case err != nil:
			s.logger.Warn("merge the default branch into an epic failed", "epic", epic.SID, "repo", sy.Repo, "head", sy.Head, "err", err)
		}
	}
}

// fetchLater fetches a sync's head into the shadow repo in the background (one fetch per
// sync at a time), then processes the epic again.
func (s *Service) fetchLater(epicID string, sy Sync) {
	s.mu.Lock()
	if s.fetching[sy.ID] {
		s.mu.Unlock()
		return
	}
	s.fetching[sy.ID] = true
	s.mu.Unlock()
	started := s.bg.Go(func(ctx context.Context) {
		defer func() {
			s.mu.Lock()
			delete(s.fetching, sy.ID)
			s.mu.Unlock()
		}()
		if s.fetchHead(ctx, epicID, sy) {
			if err := s.Process(ctx, epicID); err != nil {
				s.logger.Warn("consolidate an epic failed", "epic_id", epicID, "err", err)
			}
		}
	})
	if !started {
		s.mu.Lock()
		delete(s.fetching, sy.ID)
		s.mu.Unlock()
	}
}

// fetchHead asks the machine of the epic's latest child turn of the repo for the head (its
// checkout has it, else fetches it from its remote) and pins it in the shadow repo. It
// reports whether the head is there now; a head no machine has fails the sync, and one
// whose machine is not linked stays pending (the epic's next processing asks again).
func (s *Service) fetchHead(ctx context.Context, epicID string, sy Sync) bool {
	ep, err := s.work.Issue(ctx, epicID)
	if err != nil {
		return false
	}
	var chats []string
	children, err := s.work.Children(ctx, epicID)
	if err != nil {
		return false
	}
	for _, c := range children {
		cs, err := s.work.Chats(ctx, c.ID)
		if err != nil {
			return false
		}
		chats = append(chats, cs...)
	}
	f := snapshot.CommitFetch{RepoID: sy.RepoID, Chats: chats, Branch: sy.Branch, Commits: []string{sy.Head},
		Pins: map[string]string{headPin(ep.SID): sy.Head}}
	if br, err := s.store.Branch(ctx, epicID, sy.RepoID); err == nil {
		f.Have = nonEmpty(br.Tip, br.Base)
	}
	err = s.snaps.FetchCommits(ctx, f)
	switch {
	case err == nil:
		return true
	case errors.Is(err, snapshot.ErrConflict):
		sy.Error = "waiting for a machine that has " + gitutil.ShortSHA(sy.Head) + ": " + err.Error()
	default:
		sy.State, sy.Error = SyncFailed, "fetch "+sy.Branch+"'s head "+gitutil.ShortSHA(sy.Head)+": "+err.Error()
	}
	unlock := s.lock("epic:" + epicID)
	defer unlock()
	if cur, ok := s.syncByID(ctx, epicID, sy.ID); !ok || cur.State != SyncPending {
		return false // superseded or done meanwhile
	}
	sy.UpdatedAt = s.now().UTC()
	if err := s.store.PutSync(ctx, sy); err != nil {
		s.logger.Warn("record an epic's sync failed", "epic_id", epicID, "err", err)
	}
	s.broadcast(protocol.FleetKindEpicSync, sy)
	if sy.State == SyncFailed {
		s.work.Note(ctx, epicID, fmt.Sprintf("%s's new head %s could not be fetched to merge it into %s: %s", sy.Branch, gitutil.ShortSHA(sy.Head),
			IntegrationBranch(ep.SID), err.Error()))
	}
	return false
}

func (s *Service) syncByID(ctx context.Context, epicID, id string) (Sync, bool) {
	syncs, err := s.store.Syncs(ctx, epicID)
	if err != nil {
		return Sync{}, false
	}
	for _, sy := range syncs {
		if sy.ID == id {
			return sy, true
		}
	}
	return Sync{}, false
}

// syncOne merges one sync's head into the integration branch: errNeedFetch when the
// shadow repo lacks it. Callers hold the epic's lock.
func (s *Service) syncOne(ctx context.Context, epic Issue, sy Sync) error {
	br, err := s.store.Branch(ctx, epic.ID, sy.RepoID)
	if err != nil {
		return err
	}
	defer s.lock("shadow:" + sy.RepoID)()
	dir, err := s.shadows.Shadow(ctx, sy.RepoID)
	if err != nil {
		return err
	}
	have, err := gitutil.HaveObjects(ctx, dir, []string{sy.Head})
	if err != nil {
		return err
	}
	if len(have) == 0 {
		return errNeedFetch
	}
	if err := gitutil.SetSnapshotRefs(ctx, dir, map[string]string{headPin(epic.SID): sy.Head}); err != nil {
		return err
	}
	now := s.now().UTC()
	put := func() error {
		sy.UpdatedAt = now
		if err := s.store.PutSync(ctx, sy); err != nil {
			return err
		}
		s.broadcast(protocol.FleetKindEpicSync, sy)
		return nil
	}
	tip := cmp.Or(br.Tip, br.Base)
	msg := s.work.CommitMessage(ctx, epic.ID, sy.RepoID, fmt.Sprintf("Merge %s (%s) into epic %s", sy.Branch, gitutil.ShortSHA(sy.Head), epic.SID))
	res, merr := gitutil.MergeIntoTip(ctx, dir, tip, sy.Head, msg)
	if errors.Is(merr, gitutil.ErrMergeConflict) {
		repo, err := s.work.Repo(ctx, sy.RepoID)
		if err != nil {
			repo = RepoRef{ID: sy.RepoID, Name: sy.Repo}
		}
		fix, err := s.work.OpenResolution(ctx, Resolution{Epic: epic, Branch: sy.Branch, Repo: repo, Files: res.Conflicts, Tip: tip, Head: sy.Head})
		if err != nil {
			sy.State, sy.Error = SyncFailed, "open the conflict-resolution issue: "+err.Error()
			return put()
		}
		sy.State, sy.Files, sy.Resolution, sy.Error = SyncConflict, res.Conflicts, fix.ID, ""
		s.work.Note(ctx, epic.ID, fmt.Sprintf("Merging %s's new head %s into %s conflicts in %s: %s resolves it.", sy.Branch, gitutil.ShortSHA(sy.Head),
			br.Name, strings.Join(res.Conflicts, ", "), fix.Ref))
		return put()
	}
	if merr != nil {
		sy.State, sy.Error = SyncFailed, merr.Error()
		return put()
	}
	if res.Commit != br.Tip {
		if err := gitutil.SetBranch(ctx, dir, br.Name, res.Commit, br.Tip); err != nil {
			sy.State, sy.Error = SyncFailed, "move "+br.Name+": "+err.Error()
			return put()
		}
	}
	moved := res.Commit != br.Tip
	br.Tip, br.UpdatedAt = res.Commit, now
	if gitutil.IsAncestor(ctx, dir, br.Base, sy.Head) {
		br.Base = sy.Head // the branch is based on the default branch's new head now
	}
	if err := s.store.PutBranch(ctx, br); err != nil {
		return err
	}
	sy.State, sy.Commit, sy.Error, sy.Files = SyncMerged, res.Commit, "", nil
	if moved {
		s.work.Note(ctx, epic.ID, fmt.Sprintf("Merged %s's new head %s into %s.", sy.Branch, gitutil.ShortSHA(sy.Head), br.Name))
	}
	s.logger.Info("merged the default branch into an epic's integration branch", "epic", epic.SID, "repo", sy.Repo, "head", sy.Head,
		"tip", res.Commit, "fast_forward", res.FastForward)
	return put()
}

// resolveSyncs marks the syncs a resolution issue's merged work resolved (it holds their
// heads), and moves the branch's base to the newest of them.
func (s *Service) resolveSyncs(ctx context.Context, epicID, issueID, repoID, dir string, br *Branch) error {
	syncs, err := s.store.Syncs(ctx, epicID)
	if err != nil {
		return err
	}
	for _, sy := range syncs {
		if sy.Resolution != issueID || sy.RepoID != repoID || sy.State != SyncConflict {
			continue
		}
		sy.State, sy.Commit, sy.UpdatedAt = SyncResolved, br.Tip, s.now().UTC()
		if err := s.store.PutSync(ctx, sy); err != nil {
			return err
		}
		s.broadcast(protocol.FleetKindEpicSync, sy)
		if gitutil.IsAncestor(ctx, dir, sy.Head, br.Tip) && gitutil.IsAncestor(ctx, dir, br.Base, sy.Head) {
			br.Base = sy.Head
		}
	}
	return nil
}

func nonEmpty(xs ...string) []string {
	var out []string
	for _, x := range xs {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}
