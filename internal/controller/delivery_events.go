package controller

import (
	"cmp"
	"context"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/store"
)

// The legacy core's events (internal/events core.go): what the factory domains react to
// without the core calling them. Delivery publishes MergeLanded (the pipeline domain
// queues a run); deleting a repo or project publishes RepoDeleted / ProjectDeleted (the
// domains forget what they kept of it).

// publish puts the legacy core's events on the bus (a hub without domains drops them).
func (h *Hub) publish(ctx context.Context, evs ...events.Event) {
	if h.mods.bus == nil || len(evs) == 0 {
		return
	}
	if err := h.mods.bus.Publish(context.WithoutCancel(ctx), evs...); err != nil {
		h.logger.Warn("publish events failed", "event", evs[0].EventType(), "err", err)
	}
}

// onMerged publishes the delivery event: t's work was merged into branch of repoID at
// sha (sha "" when the forge did not say). The pipeline domain queues a run when the
// branch is the repo's default branch.
func (h *Hub) onMerged(ctx context.Context, t store.Task, repoID, branch, deliveryDefault, sha string) {
	if repoID == "" {
		return
	}
	if t.IssueID == "" && t.ID != "" {
		// A caller that names the task by id only: the issue it worked on is the task's.
		if full, err := h.store.GetTask(ctx, t.ID); err == nil {
			t.IssueID = full.IssueID
			t.ProjectID = cmp.Or(t.ProjectID, full.ProjectID)
		}
	}
	h.publish(ctx, events.MergeLanded{
		ProjectID: t.ProjectID, RepoID: repoID, TaskID: t.ID, IssueID: t.IssueID, Branch: branch, DeliveryDefault: deliveryDefault, SHA: sha,
	})
}

// repoOfRemote finds the repo a PR's remote names (the task's own repo first).
func (h *Hub) repoOfRemote(ctx context.Context, t store.Task, remoteURL string) string {
	if t.RepoID != "" {
		// A hosted repo's remote is the hub, on whatever address the machine reached it.
		if r, err := h.store.GetRepo(ctx, t.RepoID); err == nil && (remoteURL == "" || r.Hosted() ||
			gitutil.NormalizeRemoteURL(r.RemoteURL) == gitutil.NormalizeRemoteURL(remoteURL)) {
			return r.ID
		}
	}
	if remoteURL == "" {
		return t.RepoID
	}
	if r, err := h.store.GetRepoByRemoteURL(ctx, remoteURL); err == nil {
		return r.ID
	}
	return ""
}
