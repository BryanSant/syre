package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// NewTaskSpec is the "New task" line of the New session dialog's work context
// (docs/design/work-context.md, SYR-177GB): an issue the hub creates in the session's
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
	fleetapi.DispatchRequest
	NewTask *NewTaskSpec `json:"new_task,omitzero"`
}

// NewTaskDispatchError is a dispatch that failed after its new task's issue was
// created: the issue stays (so a retry dispatches on it instead of creating another),
// and the error names it.
type NewTaskDispatchError struct {
	Issue store.Issue
	Err   error
}

func (e *NewTaskDispatchError) Error() string {
	return fmt.Sprintf("created %s %q, but the session didn't start: %v", store.IssueRef(e.Issue), e.Issue.Title, e.Err)
}

func (e *NewTaskDispatchError) Unwrap() error { return e.Err }

// kindFromBranch is the issue kind a branch's type prefix implies.
func kindFromBranch(branch string) string {
	typ, _, ok := strings.Cut(strings.TrimSpace(branch), "/")
	if !ok {
		return store.IssueKindFeature
	}
	switch strings.ToLower(typ) {
	case "bug", "fix", "bugfix", "hotfix":
		return store.IssueKindBug
	case "chore":
		return store.IssueKindChore
	case "spike":
		return store.IssueKindSpike
	default:
		return store.IssueKindFeature
	}
}

// DispatchSession dispatches a session; with a new task it first creates the task's
// issue in the project (with the repo bindings) and dispatches on it, so the work key,
// placement locality and Run on apply as for any issue. The returned issue is the
// one created (zero when none was). A failed dispatch keeps the issue and returns a
// *NewTaskDispatchError.
func (s *FleetService) DispatchSession(ctx context.Context, req SessionRequest) (fleetapi.DispatchResult, store.Issue, error) {
	nt := req.NewTask
	if nt == nil || req.DryRun {
		res, err := s.DispatchTask(ctx, req.DispatchRequest)
		// A direct session on an existing issue works on it: running while it lasts
		// (SYR-80X5C; direct_issue.go).
		if err == nil && !req.DryRun && res.IssueID != "" && req.Origin == protocol.TaskOriginDirect {
			tk, sErr := s.hub.startDirectIssue(ctx, res.TaskID, res.IssueID)
			if sErr != nil {
				s.hub.logger.Warn("direct session: moving its issue to running", "issue_id", res.IssueID, "task_id", res.TaskID, "err", sErr)
			}
			return res, tk, nil
		}
		return res, store.Issue{}, err
	}
	tk, projectID, repos, err := s.createNewTaskIssue(ctx, req.ProjectID, req.RepoID, req.IssueID, req.Branch, req.UseCheckout, nt)
	if err != nil {
		return fleetapi.DispatchResult{}, tk, err
	}

	d := req.DispatchRequest
	d.ProjectID = projectID
	d.IssueID = tk.ID
	if d.RepoID == "" && len(repos) > 0 {
		d.RepoID = repos[0].ID
	}
	if strings.TrimSpace(d.Title) == "" {
		d.Title = tk.Title
	}
	res, err := s.DispatchTask(ctx, d)
	if err != nil {
		return res, tk, &NewTaskDispatchError{Issue: tk, Err: err}
	}
	// The session is working on it now: Running on the Work board, with its session,
	// back to the backlog if it ends with nothing to review (direct_issue.go).
	if updated, sErr := s.hub.startDirectIssue(ctx, res.TaskID, tk.ID); sErr == nil {
		tk = updated
	}
	return res, tk, nil
}

// createNewTaskIssue creates the backlog issue and its repo bindings for a new task.
// If binding fails after creating the issue, it returns the created issue and a
// *NewTaskDispatchError so the caller can retry on the same issue.
func (s *FleetService) createNewTaskIssue(ctx context.Context, projectRef, repoRef, issueRef, branch string, useCheckout *bool, nt *NewTaskSpec) (store.Issue, string, []store.Repo, error) {
	title := strings.TrimSpace(nt.Title)
	if title == "" {
		return store.Issue{}, "", nil, fmt.Errorf("%w: new_task.title is required", store.ErrInvalidWork)
	}
	if strings.TrimSpace(issueRef) != "" {
		return store.Issue{}, "", nil, fmt.Errorf("%w: issue_id and new_task are exclusive", store.ErrInvalidWork)
	}

	// The project: the request's, else its repo's.
	projectID := ids.Resolve(ctx, s.store, ids.Project, strings.TrimSpace(projectRef))
	repoIDs := append([]string(nil), nt.RepoIDs...)
	if len(repoIDs) == 0 && strings.TrimSpace(repoRef) != "" {
		repoIDs = []string{repoRef}
	}
	repos := make([]store.Repo, 0, len(repoIDs))
	for _, ref := range repoIDs {
		repo, err := s.resolveRepoInProject(ctx, projectID, ref)
		if err != nil {
			return store.Issue{}, "", nil, fmt.Errorf("repo %s: %w", ref, err)
		}
		if projectID == "" {
			if pid, ok := repo.UnambiguousProjectID(); ok {
				projectID = pid
			}
		}
		if projectID != "" && !repo.HasProject(projectID) {
			return store.Issue{}, "", nil, fmt.Errorf("%w: repo %s isn't in the session's project", store.ErrInvalidWork, repo.Name)
		}
		repos = append(repos, repo)
	}
	if projectID == "" || projectID == store.DefaultProjectID {
		return store.Issue{}, "", nil, fmt.Errorf("%w: a new task needs a project", store.ErrInvalidWork)
	}
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return store.Issue{}, "", nil, fmt.Errorf("project %s: %w", projectID, err)
	}

	kind := strings.TrimSpace(nt.Kind)
	if kind == "" {
		kind = kindFromBranch(branch)
	}
	// Backlog until the session is dispatched (then running), so autopilot never picks
	// it up as well, and a failed dispatch leaves it in the backlog.
	tk, err := s.store.CreateIssue(ctx, store.Issue{ProjectID: projectID, Kind: kind, Title: title, Status: store.IssueStatusBacklog})
	if err != nil {
		return store.Issue{}, "", nil, err
	}
	var bindErr error
	for i, repo := range repos {
		b := store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}
		// The session's repo keeps the branch the user saw, so later work continues it.
		if i == 0 && derefBool(useCheckout) {
			b.TargetBranch = strings.TrimSpace(branch)
		}
		if err := s.store.PutIssueRepoBinding(ctx, b); err != nil {
			bindErr = errors.Join(bindErr, err)
		}
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindIssue, tk)
	if bindErr != nil {
		return tk, projectID, repos, &NewTaskDispatchError{Issue: tk, Err: fmt.Errorf("binding its repos: %w", bindErr)}
	}
	return tk, projectID, repos, nil
}

func derefBool(b *bool) bool { return b != nil && *b }
