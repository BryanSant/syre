package snapshot

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
)

// Retention and reaping (docs/design/snapshots.md, "Retention"): a chat's snapshots go
// with the chat, its repo or its project; an issue's chats keep theirs for DeliveredFor
// (90 days) after the issue's work landed. Rows are never touched by the 30-day event
// compaction. Reaped turns' refs leave the shadow repo, and a gc then drops their
// objects; the machine is told to drop the refs it still has.

// OnMergeLanded starts the retention clock of the issue's chats (subscriber
// snapshot.clock-delivered-issue). Idempotent: the first landing's time is kept.
func (s *Service) OnMergeLanded(ctx context.Context, m events.Meta, ev events.MergeLanded) error {
	if ev.IssueID == "" {
		return nil
	}
	return s.store.Delivered(ctx, ev.IssueID, m.At)
}

// OnChatDeleted reaps a deleted chat's snapshots (subscriber snapshot.reap-deleted-chat):
// its rows, its refs in the shadow repos and, when its machine is linked, on the machine.
// Idempotent: a chat already reaped has nothing left.
func (s *Service) OnChatDeleted(ctx context.Context, _ events.Meta, ev events.ChatDeleted) error {
	return s.reapChat(ctx, ev.ChatID)
}

// OnProjectDeleted reaps the snapshots of a deleted project's chats (subscriber
// snapshot.reap-deleted-project).
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	chats, err := s.store.ProjectChats(ctx, ev.ProjectID)
	if err != nil {
		return err
	}
	for _, c := range chats {
		if err := s.reapChat(ctx, c.ID); err != nil {
			return err
		}
	}
	return nil
}

// OnRepoDeleted deletes a deleted repo's rows and its shadow repo (subscriber
// snapshot.forget-deleted-repo).
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	if err := s.store.DeleteRepo(ctx, ev.RepoID); err != nil {
		return err
	}
	if s.shadows == nil {
		return nil
	}
	return s.shadows.DeleteShadow(ctx, ev.RepoID)
}

func (s *Service) reapChat(ctx context.Context, chatID string) error {
	rows, err := s.store.DeleteChat(ctx, chatID)
	if err != nil {
		return err
	}
	s.dropRefs(ctx, rows)
	return nil
}

// dropRefs deletes deleted rows' refs from their shadow repos and asks their machines to
// drop theirs (best effort: a machine offline keeps them until its chat's next reap).
func (s *Service) dropRefs(ctx context.Context, rows []Snapshot) {
	if len(rows) == 0 || s.shadows == nil {
		return
	}
	type chatRepo struct{ sid, repoID, repo string }
	type machineChat struct{ machine, sid string }
	refs := map[chatRepo][]int{}
	checkouts := map[machineChat][]string{}
	for _, r := range rows {
		k := chatRepo{r.ChatSID, r.RepoID, gitutil.RefSegmentFor(r.Repo)}
		refs[k] = append(refs[k], r.Seq)
		mc := machineChat{r.MachineID, r.ChatSID}
		if r.Checkout != "" && !slices.Contains(checkouts[mc], r.Checkout) {
			checkouts[mc] = append(checkouts[mc], r.Checkout)
		}
	}
	for k, seqs := range refs {
		func() {
			defer s.lock("shadow:" + k.repoID)()
			dir, err := s.shadows.Shadow(ctx, k.repoID)
			if err != nil {
				s.logger.Warn("reap snapshot refs: no shadow repo", "repo_id", k.repoID, "err", err)
				return
			}
			for _, seq := range seqs {
				if err := gitutil.DeleteTurnSnapshots(ctx, dir, k.sid, seq, k.repo); err != nil {
					s.logger.Warn("reap snapshot refs failed", "repo_id", k.repoID, "chat", k.sid, "seq", seq, "err", err)
				}
			}
		}()
	}
	if s.fleet == nil {
		return
	}
	for mc, dirs := range checkouts {
		if err := s.fleet.Send(mc.machine, protocol.MsgSnapshotReap, protocol.SnapshotReap{ChatSID: mc.sid, Checkouts: dirs}); err != nil {
			s.logger.Debug("ask a machine to reap a chat's snapshot refs failed", "machine", mc.machine, "chat", mc.sid, "err", err)
		}
	}
}

// Compacted is one retention batch's work.
type Compacted struct {
	Rows int64
	Done bool
}

// Compact deletes up to limit rows of chats whose issue's work landed more than
// DeliveredFor ago, with their refs, and gc's the shadow repos it reaped from. Done
// reports nothing more is due.
func (s *Service) Compact(ctx context.Context, now time.Time, limit int) (Compacted, error) {
	rows, err := s.store.Expired(ctx, now.Add(-s.cfg.DeliveredFor), limit)
	if err != nil {
		return Compacted{}, err
	}
	if len(rows) == 0 {
		return Compacted{Done: true}, nil
	}
	ids := make([]string, 0, len(rows))
	var repos []string
	for _, r := range rows {
		ids = append(ids, r.ID)
		if !slices.Contains(repos, r.RepoID) {
			repos = append(repos, r.RepoID)
		}
	}
	if err := s.store.DeleteRows(ctx, ids); err != nil {
		return Compacted{}, err
	}
	s.dropRefs(ctx, rows)
	if s.shadows != nil {
		for _, id := range repos {
			if err := s.shadows.GCShadow(ctx, id); err != nil {
				s.logger.Warn("gc a shadow repo failed", "repo_id", id, "err", err)
			}
		}
	}
	return Compacted{Rows: int64(len(rows)), Done: len(rows) < limit}, nil
}

// RepoSettings is a repo's snapshot settings.
func (s *Service) RepoSettings(ctx context.Context, repoID string) (RepoSettings, error) {
	id, err := s.repos.RepoID(ctx, strings.TrimSpace(repoID))
	if err != nil {
		return RepoSettings{}, err
	}
	return s.store.RepoSettings(ctx, id)
}

// SetRepoSettings changes a repo's snapshot settings.
func (s *Service) SetRepoSettings(ctx context.Context, set RepoSettings) (RepoSettings, error) {
	id, err := s.repos.RepoID(ctx, strings.TrimSpace(set.RepoID))
	if err != nil {
		return RepoSettings{}, err
	}
	set.RepoID = id
	if err := s.store.SetRepoSettings(ctx, set); err != nil {
		return RepoSettings{}, err
	}
	return set, nil
}
