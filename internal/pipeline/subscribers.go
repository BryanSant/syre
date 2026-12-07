package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/githost"
)

// Subscribers: what the domain does when other domains' events arrive. The composition
// root subscribes them (events.On); each is idempotent, as at-least-once delivery
// requires.

// OnMergeLanded queues a run at the merged commit when the merge went into the repo's
// default branch (at the branch's head when the forge did not say which commit). A
// commit that was not pushed is only in the checkouts that have it: placement's
// locality keeps a repo without a remote on those machines. The run is keyed by the
// event, so a redelivery returns the run the first delivery queued.
func (s *Service) OnMergeLanded(ctx context.Context, m events.Meta, ev events.MergeLanded) error {
	if ev.RepoID == "" {
		return nil
	}
	repo, err := s.repos.Repo(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if repo.Hosted {
		// The merge's push reaches the git host, whose RefsUpdated queues the run.
		return nil
	}
	if !TriggerBranch(repo.DefaultBranch, ev.Branch, ev.DeliveryDefault) {
		return nil
	}
	projectID := ev.ProjectID
	if !repo.HasProject(projectID) && len(repo.ProjectIDs) > 0 {
		projectID = repo.ProjectIDs[0]
	}
	_, err = s.Queue(context.WithoutCancel(ctx), Request{
		ProjectID: projectID, RepoID: repo.ID, Ref: ev.Branch, SHA: ev.SHA, Trigger: TriggerMerge, TaskID: ev.TaskID,
		Key: "merge:" + strconv.FormatInt(m.ID, 10),
	})
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
		// Nothing to run (a ref git would refuse, a repo gone since): retrying cannot help.
		s.logger.Warn("queue pipeline run after merge failed", "task_id", ev.TaskID, "repo", repo.Name, "err", err)
		return nil
	}
	return err
}

// OnRefsUpdated queues a run at the new head of a repo's default branch when a push moved
// it: any push to a hosted repo (a delivery's, a person's, an import), or a push made
// outside Syre that the git host saw by polling a repo's external remote. A deleted
// branch, a tag, another branch and every branch under syre/ start nothing. The run is
// keyed by the event, so a redelivery returns the run the first delivery queued; a
// polled head that already has a run (a merge Syre made, whose MergeLanded queued it) is
// not run again (Request.Once).
func (s *Service) OnRefsUpdated(ctx context.Context, m events.Meta, ev githost.RefsUpdated) error {
	if ev.RepoID == "" {
		return nil
	}
	repo, err := s.repos.Repo(ctx, ev.RepoID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, c := range ev.Changes {
		branch := c.Branch()
		if c.New == "" || !TriggerBranch(repo.DefaultBranch, branch, ev.DefaultBranch) {
			continue
		}
		projectID := ev.ProjectID
		if !repo.HasProject(projectID) && len(repo.ProjectIDs) > 0 {
			projectID = repo.ProjectIDs[0]
		}
		_, err := s.Queue(context.WithoutCancel(ctx), Request{
			ProjectID: projectID, RepoID: repo.ID, Ref: branch, SHA: c.New, Trigger: TriggerPush,
			Key: "push:" + strconv.FormatInt(m.ID, 10) + ":" + branch, Once: ev.Polled,
		})
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
			s.logger.Warn("queue pipeline run after push failed", "repo", repo.Name, "ref", branch, "err", err)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// OnRepoDeleted deletes a deleted repo's runs, with their steps and artifacts (their
// blobs go with the blob domain's next sweep). Deleting nothing is fine.
func (s *Service) OnRepoDeleted(ctx context.Context, _ events.Meta, ev events.RepoDeleted) error {
	if ev.RepoID == "" {
		return nil
	}
	if _, err := s.store.DeleteRuns(ctx, "", ev.RepoID); err != nil {
		return fmt.Errorf("delete runs of repo %s: %w", ev.RepoID, err)
	}
	return nil
}

// OnProjectDeleted deletes a deleted project's runs.
func (s *Service) OnProjectDeleted(ctx context.Context, _ events.Meta, ev events.ProjectDeleted) error {
	if ev.ProjectID == "" {
		return nil
	}
	if _, err := s.store.DeleteRuns(ctx, ev.ProjectID, ""); err != nil {
		return fmt.Errorf("delete runs of project %s: %w", ev.ProjectID, err)
	}
	return nil
}
