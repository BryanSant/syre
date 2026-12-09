package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// A direct session on an issue (SYR-80X5C): one the user starts on an issue from the
// New session dialog (a new task or an existing issue), outside autopilot. Starting it
// moves the issue to running and remembers on the task where the issue was; ending it
// moves the issue on. Leased (autopilot) issues are never touched here: their chat
// events move them (issue_leases.go).

// directIssueFrom lists the statuses a direct session moves to running when it starts
// on the issue; the task remembers which one it was. A running issue is already being
// worked on, and a done or canceled one is closed.
var directIssueFrom = map[store.IssueStatus]bool{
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
	h.broadcastFleetUpdate(protocol.FleetKindIssue, updated)
	return updated, nil
}

// endDirectIssueSession moves on the issue of a direct session that just ended, once
// no other direct session is live on it: to review when the sessions since the one that
// moved it to running left changes; else to awaiting_decision when this one failed (an
// interactive exit code is not a verdict on the issue, so never failed); else back to
// the status it came from (backlog when unknown). An issue that holds a lease, or that
// is no longer running or awaiting_decision (the user or autopilot moved it), is left alone.
// A chat's session also tells its chat how it ended and where the issue went.
func (h *Hub) endDirectIssueSession(ctx context.Context, t store.Task) {
	if t.IssueID == "" || !isDirectIssueSession(t) {
		return
	}
	note := "Session ended."
	if isDirectChatSession(t) && t.ParentChatID != "" {
		defer func() { h.noteDirectChatSessionEnd(t.ParentChatID, note) }()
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
			note = "Session ended: the issue stays Running while another session is on it."
			return // another session is still on it: its end moves the issue
		}
	}
	// This run of the issue: the direct sessions since the one that moved it to
	// running (the list is newest first, so down to that one), this one included.
	changes, from := false, store.IssueStatus("")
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

	next, why := from, "without changes"
	var pulseKind protocol.ErrorKind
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
	note = "Session ended: issue moved to " + issueStatusLabel(updated.Status) + "."
	body := fmt.Sprintf("Session %s (%s) %s %s: moved to %s.", t.SID, t.Agent, directSessionEnd(t), why, updated.Status)
	_, _ = h.store.CreateIssueComment(ctx, store.IssueComment{IssueID: tk.ID, Author: "syre", Body: body, CreatedAt: time.Now().UTC()})
	h.logger.Info("direct session ended; issue moved", "issue_sid", tk.SID, "task_sid", t.SID, "task_status", t.Status, "issue_status", updated.Status)
}

// noteDirectChatSessionEnd writes note into the transcript of the chat whose session
// just ended (a notice line), so the chat says the session ended and where its issue
// went. It runs apart from the caller, which may hold the chat's lock; a chat deleted
// meanwhile gets nothing.
func (h *Hub) noteDirectChatSessionEnd(chatID, note string) {
	h.goBackground(func(ctx context.Context) {
		if _, err := h.store.GetChatSession(ctx, chatID); err != nil {
			return
		}
		h.emitChatEvent(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: note}, hubchat.EmitOpts{})
	})
}

// issueStatusLabel names an issue status as the board does ("awaiting_decision" is
// "Awaiting decision").
func issueStatusLabel(status store.IssueStatus) string {
	return textutil.Capitalize(strings.ReplaceAll(string(status), "_", " "))
}

// A direct session can also be an agent chat the user starts on an issue (POST
// /api/chats with issue_id or new_task). Such a chat is backed by a chat task (mode
// "chat", origin direct) that is the session, open for as long as the chat is:
// startDirectIssue moves the issue to running when the chat is created, and the issue
// stays running across every turn. The task is running while a turn runs and idle
// between turns (the chat is open and waits for the user); a turn that ends, is stopped
// or fails with an error leaves the session open. The session ends once, through
// endDirectIssueSession: completed when the user stops or deletes the chat between
// turns, canceled when that interrupts a turn or the user cancels the task, failed when
// the chat's machine is removed from the fleet (the chat can no longer take a turn
// there). A turn the user sends to a chat whose session ended starts a new session: a
// new task, and the issue moves to running again.
//
// The backing task is the chat's, not a run: it takes no machine, project or
// subscription slot. Its turns count where every chat's turn counts, through the chat's
// own status (isDirectChatSession).

// directChatActivityEvery bounds how often a direct chat's agent activity is written to
// its task (every turn end is written at once).
const directChatActivityEvery = 15 * time.Second

// newDirectChatTask stores the task that backs a session of cs, an agent chat the user
// started on cs.IssueID, with status (idle for a chat just created, running for a
// session a turn starts). repoRef names the chat's repo when the request did; else the
// issue's first bound repo is the task's.
func (h *Hub) newDirectChatTask(ctx context.Context, cs store.ChatSession, repoRef string, status protocol.TaskStatus) (store.Task, error) {
	issue, err := h.store.GetIssue(ctx, cs.IssueID)
	if err != nil {
		return store.Task{}, err
	}
	sid, err := h.store.NewSID(ctx, ids.Task)
	if err != nil {
		return store.Task{}, err
	}
	repoID := ids.Resolve(ctx, h.store, ids.Repo, strings.TrimSpace(repoRef))
	branch := ""
	if bindings, err := h.store.ListIssueRepoBindings(ctx, issue.ID); err == nil && len(bindings) > 0 {
		b := bindings[0]
		for _, o := range bindings {
			if o.RepoID == repoID {
				b = o
			}
		}
		repoID = b.RepoID
		branch = cmp.Or(b.TargetBranch, b.BaseBranch)
	} else if _, err := h.store.GetRepo(ctx, repoID); repoID != "" && err != nil {
		repoID = ""
	}
	now := time.Now().UTC()
	causedBy := cause.From(ctx)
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
		Status:       status,
		ParentChatID: cs.ID,
		Title:        cs.Title,
		IssueID:      issue.ID,
		IssueTitle:   issue.Title,
		Cause:        &causedBy,
		CreatedAt:    now,
		StartedAt:    &now,
	}
	t.WorkKey = h.taskWorkKey(ctx, issue.ID, t, "", "")
	if err := h.store.CreateTask(ctx, t); err != nil {
		return store.Task{}, err
	}
	return t, nil
}

// startDirectChatSession starts the session t backs, once its chat is stored: the task
// shows in the timeline and the issue moves to running.
func (h *Hub) startDirectChatSession(ctx context.Context, t store.Task) {
	h.recordTaskTransition(ctx, t, "", cause.From(ctx), "")
	h.broadcastFleetUpdate(protocol.FleetKindTask, t)
	if _, err := h.startDirectIssue(ctx, t.ID, t.IssueID); err != nil {
		h.logger.Warn("direct chat: moving its issue to running", "issue_id", t.IssueID, "task_id", t.ID, "err", err)
	}
}

// directChatTask returns the task backing cs's current session, if cs is a chat the user
// started on an issue.
func (h *Hub) directChatTask(ctx context.Context, cs store.ChatSession) (store.Task, bool) {
	if cs.TaskID == "" || cs.IssueID == "" || cs.QuestionID != "" {
		return store.Task{}, false
	}
	t, err := h.store.GetTask(ctx, cs.TaskID)
	if err != nil || t.ParentChatID != cs.ID || !isDirectChatSession(t) {
		return store.Task{}, false
	}
	return t, true
}

// beginDirectChatTurn runs when the user sends a turn to cs: the open session's task
// runs; a chat whose session ended starts a new one (a new task, the issue to running).
func (h *Hub) beginDirectChatTurn(ctx context.Context, cs store.ChatSession) {
	t, ok := h.directChatTask(ctx, cs)
	if !ok {
		return
	}
	if !protocol.IsTerminalTaskStatus(t.Status) {
		if t.Status != protocol.TaskStatusRunning {
			_, _ = h.setTaskStatus(ctx, t.ID, protocol.TaskStatusRunning, "", "", nil, cause.From(ctx))
		}
		return
	}
	next, err := h.newDirectChatTask(ctx, cs, t.RepoID, protocol.TaskStatusRunning)
	if err != nil {
		h.logger.Warn("direct chat: starting a new session", "chat_id", cs.ID, "issue_id", cs.IssueID, "err", err)
		return
	}
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	cur, err := h.store.GetChatSession(ctx, cs.ID)
	if err == nil {
		cur.TaskID = next.ID
		err = h.store.UpdateChatSession(ctx, cur)
	}
	rt.mu.Unlock()
	if err != nil {
		_, _ = h.store.UpdateTaskStatus(ctx, next.ID, protocol.TaskStatusCanceled, "the chat could not take the session", "", nil, cause.From(ctx))
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindChatSession, cur)
	h.startDirectChatSession(ctx, next)
}

// syncDirectChatSession keeps the open session t of cs in step with the chat's turns:
// running while a turn runs, idle between turns (when the last one ended is recorded).
// No turn ends the session, however it ended.
func (h *Hub) syncDirectChatSession(ctx context.Context, cs store.ChatSession, t store.Task, ev protocol.AgentChatEvent) {
	if protocol.IsTerminalTaskStatus(t.Status) {
		return // the session ended; a late event of its last turn changes nothing
	}
	turnOver := false
	switch ev.Kind {
	case protocol.EventStatus:
		switch {
		case ev.Status == protocol.ChatStatusWorking:
			if t.Status == protocol.TaskStatusIdle {
				_, _ = h.setTaskStatus(ctx, t.ID, protocol.TaskStatusRunning, "", "", nil, cause.From(ctx))
			}
			return
		case ev.Status != "" && ev.Status.Idle():
			turnOver = true
		}
	case protocol.EventTurnEnd:
		turnOver = true
	case protocol.EventError:
		turnOver = true
	case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	if !turnOver || t.Status == protocol.TaskStatusIdle {
		return
	}
	summary := ""
	switch ev.Kind {
	case protocol.EventTurnEnd:
		summary = strings.TrimSpace(ev.Text)
		if summary == "" {
			summary = strings.TrimSpace(h.questions.TurnAssistantText(ctx, cs.ID, ev))
		}
	case protocol.EventError:
		if ev.Error != nil {
			summary = strings.TrimSpace(ev.Error.Message)
		}
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	at := ev.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_ = h.store.SetTaskTurnEnded(ctx, t.ID, at)
	_, _ = h.setTaskStatus(ctx, t.ID, protocol.TaskStatusIdle, summary, "", nil, cause.From(ctx))
}

// noteDirectChatActivity records on the open session of cs that its agent just reported
// something (an event from its machine), at most every directChatActivityEvery unless
// force (a turn's end).
func (h *Hub) noteDirectChatActivity(ctx context.Context, cs store.ChatSession, at time.Time, force bool) {
	if cs.IssueID == "" || cs.TaskID == "" || cs.QuestionID != "" {
		return
	}
	rt := h.chatRT(cs.ID)
	rt.mu.Lock()
	due := force || at.Sub(rt.activityNoted) >= directChatActivityEvery
	if due {
		rt.activityNoted = at
	}
	rt.mu.Unlock()
	if !due {
		return
	}
	if t, ok := h.directChatTask(ctx, cs); ok && !protocol.IsTerminalTaskStatus(t.Status) {
		_ = h.store.SetTaskAgentActive(ctx, t.ID, at)
	}
}

// keepDirectChatChanges carries the changes earlier turns of a direct chat session left
// into the digest of a turn that reports none, so the session's end sees every turn's
// changes (taskHasGitChanges reads the task's digest).
func keepDirectChatChanges(t store.Task, d *protocol.RunDigest) {
	if !isDirectChatSession(t) || digestHasChanges(*d) || strings.TrimSpace(t.DigestJSON) == "" {
		return
	}
	var prev protocol.RunDigest
	if json.Unmarshal([]byte(t.DigestJSON), &prev, protocol.JSONOptions) == nil && digestHasChanges(prev) {
		d.Git = prev.Git
	}
}

// endDirectChatSession ends the open session of cs with why (the chat was stopped or
// deleted, or its machine removed): status completed or failed, or canceled when a turn
// was running; its issue moves on (endDirectIssueSession).
func (h *Hub) endDirectChatSession(ctx context.Context, cs store.ChatSession, status protocol.TaskStatus, why string) {
	t, ok := h.directChatTask(ctx, cs)
	if !ok || protocol.IsTerminalTaskStatus(t.Status) {
		return
	}
	if status == protocol.TaskStatusCompleted && t.Status != protocol.TaskStatusIdle {
		status = protocol.TaskStatusCanceled // it interrupted a turn
	}
	_, _ = h.setTaskStatus(ctx, t.ID, status, why, "", nil, cause.From(ctx))
}

// endDirectChatSessionsOn ends the open sessions of the chats on workerID, a machine
// removed from the fleet: they fail, as a terminal session its machine lost does.
func (h *Hub) endDirectChatSessionsOn(ctx context.Context, workerID string) {
	chats, err := h.store.ListChatSessionsByWorker(ctx, workerID)
	if err != nil {
		return
	}
	for _, cs := range chats {
		h.endDirectChatSession(ctx, cs, protocol.TaskStatusFailed, "its machine was removed from the fleet")
	}
}

// isDirectChatSession reports whether t backs a chat the user started on an issue
// (newDirectChatTask). Such a task holds no capacity of its own: task counts skip it,
// and its turns count through its chat's status, as every chat's do.
func isDirectChatSession(t store.Task) bool {
	return isChatTask(t) && t.Origin == protocol.TaskOriginDirect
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
	case protocol.TaskStatusQueued, protocol.TaskStatusAssigned, protocol.TaskStatusRunning, protocol.TaskStatusIdle, protocol.TaskStatusWaitingInput, protocol.TaskStatusSuspended, protocol.TaskStatusCompleted:
		fallthrough
	default:
		return "ended"
	}
}
