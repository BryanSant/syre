package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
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

// A direct session can also be an agent chat the user starts on an issue (POST
// /api/chats with issue_id or new_task). Such a chat is backed by a chat task (mode
// "chat", origin direct), as autopilot's issue chats are, and that task is the session:
// startDirectIssue moves the issue to running when the chat is created, and the task's
// end moves it on through endDirectIssueSession, exactly as for a terminal or agent
// session. The task ends when the chat's turn ends (its work is done: completed,
// canceled when the turn was stopped, failed on an error), when the chat is stopped or
// deleted, or when the task is canceled. A later turn in the chat starts the session
// again (resumeDirectChatSession).

// newDirectChatTask stores the running chat task that backs cs, an agent chat the user
// is starting on cs.IssueID. repoRef names the chat's repo when the request did; else the
// issue's first bound repo is the task's.
func (h *Hub) newDirectChatTask(ctx context.Context, cs store.ChatSession, repoRef string) (store.Task, error) {
	issue, err := h.store.GetIssue(ctx, cs.IssueID)
	if err != nil {
		return store.Task{}, err
	}
	sid, err := h.store.NewSID(ctx, ids.Task)
	if err != nil {
		return store.Task{}, err
	}
	repoID := resolveRef(ctx, h.store, ids.Repo, strings.TrimSpace(repoRef))
	branch := ""
	if bindings, err := h.store.ListIssueRepoBindings(ctx, issue.ID); err == nil && len(bindings) > 0 {
		b := bindings[0]
		for _, o := range bindings {
			if o.RepoID == repoID {
				b = o
			}
		}
		repoID = b.RepoID
		branch = cmpOr(b.TargetBranch, b.BaseBranch)
	} else if _, err := h.store.GetRepo(ctx, repoID); repoID != "" && err != nil {
		repoID = ""
	}
	now := time.Now().UTC()
	cause := causeFrom(ctx)
	t := store.Task{
		ID:           ids.UUID(),
		SID:          sid,
		WorkerID:     cs.WorkerID,
		ProjectID:    cs.ProjectID,
		RepoID:       repoID,
		Agent:        cs.Agent,
		Model:        cs.Model,
		SessionKind:  "chat",
		Branch:       branch,
		Mode:         "chat",
		Origin:       protocol.TaskOriginDirect,
		Status:       protocol.TaskStatusRunning,
		ParentChatID: cs.ID,
		Title:        cs.Title,
		IssueID:      issue.ID,
		IssueTitle:   issue.Title,
		Cause:        &cause,
		CreatedAt:    now,
		StartedAt:    &now,
	}
	t.WorkKey = h.taskWorkKey(ctx, issue.ID, t, "", "")
	if err := h.store.CreateTask(ctx, t); err != nil {
		return store.Task{}, err
	}
	return t, nil
}

// startDirectChatSession starts the direct session of a chat the user just created on
// an issue, once the chat is stored: its task shows in the timeline and the issue moves
// to running.
func (h *Hub) startDirectChatSession(ctx context.Context, t store.Task) {
	h.recordTaskTransition(ctx, t, "", causeFrom(ctx), "")
	h.broadcastFleetUpdate("task", t)
	if _, err := h.startDirectIssue(ctx, t.ID, t.IssueID); err != nil {
		h.logger.Warn("direct chat: moving its issue to running", "issue_id", t.IssueID, "task_id", t.ID, "err", err)
	}
}

// directChatTask returns the direct session task backing cs, if it has one.
func (h *Hub) directChatTask(ctx context.Context, cs store.ChatSession) (store.Task, bool) {
	if cs.TaskID == "" || cs.IssueID == "" || cs.QuestionID != "" {
		return store.Task{}, false
	}
	t, err := h.store.GetTask(ctx, cs.TaskID)
	if err != nil || t.ParentChatID != cs.ID || t.Mode != "chat" || !isDirectIssueSession(t) {
		return store.Task{}, false
	}
	return t, true
}

// resumeDirectChatSession starts the direct session of cs again when the user sends a
// turn after it ended: the task runs again and the issue moves to running from where
// the last session left it.
func (h *Hub) resumeDirectChatSession(ctx context.Context, cs store.ChatSession) {
	t, ok := h.directChatTask(ctx, cs)
	if !ok || !protocol.IsTerminalTaskStatus(t.Status) {
		return
	}
	// What it found the issue in last time is history now: startDirectIssue records
	// where the issue is when this session starts, or nothing when it joins another.
	if err := h.store.SetTaskIssueFrom(ctx, t.ID, ""); err != nil {
		return
	}
	if _, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusRunning, "", "", nil, causeFrom(ctx)); err != nil {
		return
	}
	if _, err := h.startDirectIssue(ctx, t.ID, t.IssueID); err != nil {
		h.logger.Warn("direct chat: moving its issue to running", "issue_id", t.IssueID, "task_id", t.ID, "err", err)
	}
}

// endDirectChatSession ends the direct session of cs, if it is live, as canceled with
// why (the chat was stopped or deleted): its issue moves on.
func (h *Hub) endDirectChatSession(ctx context.Context, cs store.ChatSession, why string) {
	t, ok := h.directChatTask(ctx, cs)
	if !ok || protocol.IsTerminalTaskStatus(t.Status) {
		return
	}
	_, _ = h.setTaskStatus(ctx, t.ID, protocol.TaskStatusCanceled, why, "", nil, causeFrom(ctx))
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
