package controller

import (
	"cmp"
	"context"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// taskRepoBindings is the checkout binding of a task dispatched for a project repo
// (task.RepoID) that the issue-chat path does not already provision: an ad-hoc task,
// or a PTY run for an issue. syred provisions <root>/.syre/checkouts/<sid>/<repo> (the
// issue's sid, else the task's), a local clone of the machine's checkout (or of its
// clone of the repo's remote, or of the hub's URL of a hosted repo, when it has none),
// on the requested branch, else the issue's branch, else syre/<task sid>, and prepares
// it from the repo's .syre/checkout.toml. The agent then starts inside that checkout
// instead of the home folder. Nil when the task names no repo, or names its own folder
// (a path the caller chose wins).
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
	checkout, _ := h.repoCheckoutPath(ctx, workerID, repo)
	target := strings.TrimSpace(t.Branch)
	if target == "" && t.IssueID != "" {
		if tk, tErr := h.store.GetIssue(ctx, t.IssueID); tErr == nil {
			target = h.issueBranch(ctx, tk)
		}
	}
	if target == "" {
		target = "syre/" + cmp.Or(t.SID, t.ID)
	}
	return []protocol.TaskRepoBinding{{
		RepoID:       repo.ID,
		RepoName:     repo.Name,
		RemoteURL:    h.repoRemote(ctx, repo, workerID),
		Hosted:       repo.Hosted(),
		CheckoutPath: checkout,
		BaseBranch:   strings.TrimSpace(repo.DefaultBranch),
		TargetBranch: target,
	}}
}
