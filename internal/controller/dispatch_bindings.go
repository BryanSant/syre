package controller

import (
	"context"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// taskRepoBindings is the worktree binding of a task dispatched for a project repo
// (task.RepoID) that the ticket-chat path does not already provision: an ad-hoc task,
// or a PTY run for a ticket. syred provisions <root>/.syre/tickets/<task sid>/<repo>
// from the machine's checkout (cloning RemoteURL when it has none), on the requested
// branch, else the ticket's branch, else syre/<task sid>. The agent then starts inside
// that worktree instead of the home folder. Nil when the task names no repo, or names
// its own folder (a path the caller chose wins).
func (h *Hub) taskRepoBindings(ctx context.Context, t store.Task, workerID string) []protocol.TaskRepoBinding {
	if strings.TrimSpace(t.RepoID) == "" || workerID == "" || t.Agent == "shell" || t.SessionKind == "terminal" {
		return nil
	}
	if wd := strings.TrimSpace(t.Workdir); wd != "" && wd != "~" {
		return nil
	}
	repo, err := h.store.GetRepo(ctx, t.RepoID)
	if err != nil {
		return nil
	}
	checkout, _ := h.WorkerCheckoutPath(ctx, workerID, repo.RemoteURL)
	target := strings.TrimSpace(t.Branch)
	if target == "" && t.TicketID != "" {
		if tk, tErr := h.store.GetTicket(ctx, t.TicketID); tErr == nil {
			target = h.ticketBranch(ctx, tk)
		}
	}
	if target == "" {
		target = "syre/" + cmpOr(t.SID, t.ID)
	}
	return []protocol.TaskRepoBinding{{
		RepoName:     repo.Name,
		RemoteURL:    repo.RemoteURL,
		CheckoutPath: checkout,
		BaseBranch:   strings.TrimSpace(repo.DefaultBranch),
		TargetBranch: target,
	}}
}
