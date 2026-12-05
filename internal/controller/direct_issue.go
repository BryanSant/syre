package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A direct session on an issue (SYR-80X5C): one the user starts on an issue from the
// New session dialog (a new task or an existing issue), outside autopilot. Starting it
// moves the issue to running and remembers on the task where the issue was; ending it
// moves the issue on. Leased (autopilot) issues are never touched here: their chat
// events move them (issue_leases.go).

// directIssueFrom lists the statuses a direct session moves to running when it starts
// on the issue; the task remembers which one it was. A running issue is already being
// worked on, and a done or canceled one is closed.
var directIssueFrom = map[string]bool{
	store.IssueStatusBacklog:          true,
	store.IssueStatusReady:            true,
	store.IssueStatusReview:           true,
	store.IssueStatusAwaitingDecision: true,
	store.IssueStatusFailed:           true,
}

// startDirectIssue moves the issue of a direct session that just started to running,
// unless it is leased or not in a status a session takes over, and records on the task
// the status it came from. It returns the issue as it now is.
func (h *Hub) startDirectIssue(ctx context.Context, taskID, issueID string) (store.Issue, error) {
	tk, err := h.store.GetIssue(ctx, issueID)
	if err != nil {
		return store.Issue{}, err
	}
	if tk.Lease != nil || !directIssueFrom[tk.Status] {
		return tk, nil
	}
	from := tk.Status
	if err := h.store.SetTaskIssueFrom(ctx, taskID, from); err != nil {
		return tk, err
	}
	tk.Status = store.IssueStatusRunning
	updated, err := h.store.UpdateIssue(ctx, tk)
	if err != nil {
		return tk, err
	}
	h.broadcastFleetUpdate("issue", updated)
	return updated, nil
}

// endDirectIssueSession moves on the issue of a direct session that just ended, once
// no other direct session is live on it: to review when the sessions since the one that
// moved it to running left changes; else to awaiting_decision when this one failed (an
// interactive exit code is not a verdict on the issue, so never failed); else back to
// the status it came from (backlog when unknown). An issue that holds a lease, or that
// is no longer running or awaiting_decision (the user or autopilot moved it), is left alone.
func (h *Hub) endDirectIssueSession(ctx context.Context, t store.Task) {
	if t.IssueID == "" || !isDirectIssueSession(t) {
		return
	}
	tk, err := h.store.GetIssue(ctx, t.IssueID)
	if err != nil || tk.Lease != nil {
		return
	}
	if tk.Status != store.IssueStatusRunning && tk.Status != store.IssueStatusAwaitingDecision {
		return
	}
	tasks, err := h.store.ListTasksByIssue(ctx, tk.ID)
	if err != nil {
		return
	}
	for _, o := range tasks {
		if o.ID != t.ID && isDirectIssueSession(o) && !protocol.IsTerminalTaskStatus(o.Status) {
			return // another session is still on it: its end moves the issue
		}
	}
	// This run of the issue: the direct sessions since the one that moved it to
	// running (the list is newest first, so down to that one), this one included.
	changes, from := false, ""
	for _, o := range tasks {
		if o.ID == t.ID {
			o = t
		}
		if !isDirectIssueSession(o) {
			continue
		}
		changes = changes || taskHasGitChanges(o)
		if o.IssueFrom != "" {
			from = o.IssueFrom
			break
		}
	}
	if !directIssueFrom[from] {
		from = store.IssueStatusBacklog
	}

	next, why, pulseKind := from, "without changes", ""
	switch {
	case changes:
		next, why = store.IssueStatusReview, "with changes to review"
	case t.Status == protocol.TaskStatusFailed:
		next, pulseKind = store.IssueStatusAwaitingDecision, protocol.ErrKindAgentError
	}
	updated, ok := h.setUnleasedIssueStatus(ctx, tk, next, &t, nil, pulseKind)
	if !ok {
		return
	}
	body := fmt.Sprintf("Session %s (%s) %s %s: moved to %s.", t.SID, t.Agent, directSessionEnd(t), why, updated.Status)
	_, _ = h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: tk.ID, Author: "syre", Body: body, CreatedAt: time.Now().UTC()})
	h.logger.Info("direct session ended; issue moved", "issue_sid", tk.SID, "task_sid", t.SID, "task_status", t.Status, "issue_status", updated.Status)
}

// isDirectIssueSession reports whether t is a direct session on its issue: one the
// user started, or one that moved its issue to running.
func isDirectIssueSession(t store.Task) bool {
	return t.Origin == protocol.TaskOriginDirect || t.IssueFrom != ""
}

// directSessionEnd says how a session ended, for the issue comment.
func directSessionEnd(t store.Task) string {
	switch t.Status {
	case protocol.TaskStatusFailed:
		if t.ExitCode != nil {
			return fmt.Sprintf("failed (exit %d)", *t.ExitCode)
		}
		return "failed"
	case protocol.TaskStatusCanceled:
		return "was stopped"
	default:
		return "ended"
	}
}
