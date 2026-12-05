package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// NewTaskSpec is the "New task" line of the New session dialog's work context
// (docs/design/work-context.md, SYR-177GB): a ticket the hub creates in the session's
// project, bound to the chosen repos, just before it dispatches the session on it.
type NewTaskSpec struct {
	Title string `json:"title"`
	// Kind defaults to what the branch's type prefix implies (bug/…, chore/…, …;
	// feature otherwise).
	Kind string `json:"kind,omitempty"`
	// RepoIDs are the repos to bind (default: the session's repo_id).
	RepoIDs []string `json:"repo_ids,omitempty"`
}

// SessionRequest is the body of POST /api/tasks: a dispatch, optionally for a new
// task that doesn't exist yet.
type SessionRequest struct {
	DispatchRequest
	NewTask *NewTaskSpec `json:"new_task,omitzero"`
}

// NewTaskDispatchError is a dispatch that failed after its new task's ticket was
// created: the ticket stays (so a retry dispatches on it instead of creating another),
// and the error names it.
type NewTaskDispatchError struct {
	Ticket store.Ticket
	Err    error
}

func (e *NewTaskDispatchError) Error() string {
	return fmt.Sprintf("created %s %q, but the session didn't start: %v", store.TicketRef(e.Ticket), e.Ticket.Title, e.Err)
}

func (e *NewTaskDispatchError) Unwrap() error { return e.Err }

// kindFromBranch is the ticket kind a branch's type prefix implies.
func kindFromBranch(branch string) string {
	typ, _, ok := strings.Cut(strings.TrimSpace(branch), "/")
	if !ok {
		return store.TicketKindFeature
	}
	switch strings.ToLower(typ) {
	case "bug", "fix", "bugfix", "hotfix":
		return store.TicketKindBug
	case "chore":
		return store.TicketKindChore
	case "spike":
		return store.TicketKindSpike
	default:
		return store.TicketKindFeature
	}
}

// DispatchSession dispatches a session; with a new task it first creates the task's
// ticket in the project (with the repo bindings) and dispatches on it, so the work key,
// placement locality and Run on apply as for any ticket. The returned ticket is the
// one created (zero when none was). A failed dispatch keeps the ticket and returns a
// *NewTaskDispatchError.
func (s *FleetService) DispatchSession(ctx context.Context, req SessionRequest) (DispatchResult, store.Ticket, error) {
	nt := req.NewTask
	if nt == nil || req.DryRun {
		res, err := s.DispatchTask(ctx, req.DispatchRequest)
		// A direct session on an existing ticket works on it: running while it lasts
		// (SYR-80X5C; direct_ticket.go).
		if err == nil && !req.DryRun && res.TicketID != "" && req.Origin == protocol.TaskOriginDirect {
			tk, sErr := s.hub.startDirectTicket(ctx, res.TaskID, res.TicketID)
			if sErr != nil {
				s.hub.logger.Warn("direct session: moving its ticket to running", "ticket_id", res.TicketID, "task_id", res.TaskID, "err", sErr)
			}
			return res, tk, nil
		}
		return res, store.Ticket{}, err
	}
	tk, projectID, repos, err := s.createNewTaskTicket(ctx, req.ProjectID, req.RepoID, req.TicketID, req.Branch, req.UseWorktree, nt)
	if err != nil {
		return DispatchResult{}, tk, err
	}

	d := req.DispatchRequest
	d.ProjectID = projectID
	d.TicketID = tk.ID
	if d.RepoID == "" && len(repos) > 0 {
		d.RepoID = repos[0].ID
	}
	if strings.TrimSpace(d.Title) == "" {
		d.Title = tk.Title
	}
	res, err := s.DispatchTask(ctx, d)
	if err != nil {
		return res, tk, &NewTaskDispatchError{Ticket: tk, Err: err}
	}
	// The session is working on it now: Running on the Work board, with its session,
	// back to the backlog if it ends with nothing to review (direct_ticket.go).
	if updated, sErr := s.hub.startDirectTicket(ctx, res.TaskID, tk.ID); sErr == nil {
		tk = updated
	}
	return res, tk, nil
}

// createNewTaskTicket creates the backlog ticket and its repo bindings for a new task.
// If binding fails after creating the ticket, it returns the created ticket and a
// *NewTaskDispatchError so the caller can retry on the same ticket.
func (s *FleetService) createNewTaskTicket(ctx context.Context, projectRef, repoRef, ticketRef, branch string, useWorktree *bool, nt *NewTaskSpec) (store.Ticket, string, []store.Repo, error) {
	title := strings.TrimSpace(nt.Title)
	if title == "" {
		return store.Ticket{}, "", nil, fmt.Errorf("%w: new_task.title is required", store.ErrInvalidWork)
	}
	if strings.TrimSpace(ticketRef) != "" {
		return store.Ticket{}, "", nil, fmt.Errorf("%w: ticket_id and new_task are exclusive", store.ErrInvalidWork)
	}

	// The project: the request's, else its repo's.
	projectID := resolveRef(ctx, s.store, ids.Project, strings.TrimSpace(projectRef))
	repoIDs := append([]string(nil), nt.RepoIDs...)
	if len(repoIDs) == 0 && strings.TrimSpace(repoRef) != "" {
		repoIDs = []string{repoRef}
	}
	repos := make([]store.Repo, 0, len(repoIDs))
	for _, ref := range repoIDs {
		repo, err := s.resolveRepoInProject(ctx, projectID, ref)
		if err != nil {
			return store.Ticket{}, "", nil, fmt.Errorf("repo %s: %w", ref, err)
		}
		if projectID == "" {
			if pid, ok := repo.UnambiguousProjectID(); ok {
				projectID = pid
			}
		}
		if projectID != "" && !repo.HasProject(projectID) {
			return store.Ticket{}, "", nil, fmt.Errorf("%w: repo %s isn't in the session's project", store.ErrInvalidWork, repo.Name)
		}
		repos = append(repos, repo)
	}
	if projectID == "" || projectID == store.DefaultProjectID {
		return store.Ticket{}, "", nil, fmt.Errorf("%w: a new task needs a project", store.ErrInvalidWork)
	}
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return store.Ticket{}, "", nil, fmt.Errorf("project %s: %w", projectID, err)
	}

	kind := strings.TrimSpace(nt.Kind)
	if kind == "" {
		kind = kindFromBranch(branch)
	}
	// Backlog until the session is dispatched (then running), so autopilot never picks
	// it up as well, and a failed dispatch leaves it in the backlog.
	tk, err := s.store.CreateTicket(ctx, store.Ticket{ProjectID: projectID, Kind: kind, Title: title, Status: store.TicketStatusBacklog})
	if err != nil {
		return store.Ticket{}, "", nil, err
	}
	var bindErr error
	for i, repo := range repos {
		b := store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}
		// The session's repo keeps the branch the user saw, so later work continues it.
		if i == 0 && derefBool(useWorktree) {
			b.TargetBranch = strings.TrimSpace(branch)
		}
		if err := s.store.PutTicketRepoBinding(ctx, b); err != nil {
			bindErr = errors.Join(bindErr, err)
		}
	}
	s.hub.broadcastFleetUpdate("ticket", tk)
	if bindErr != nil {
		return tk, projectID, repos, &NewTaskDispatchError{Ticket: tk, Err: fmt.Errorf("binding its repos: %w", bindErr)}
	}
	return tk, projectID, repos, nil
}

func derefBool(b *bool) bool { return b != nil && *b }
