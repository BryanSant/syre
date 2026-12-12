package controller

import (
	"context"
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

func (h *Hub) handleExternalSession(ctx context.Context, workerID string, p protocol.ExternalSessionPayload) {
	// A non-released managed chat on this worker already owns this agent session:
	// ignore observer reports for it (e.g. after a syred restart wipes its in-memory
	// ManagedSet) so we never create or reopen a duplicate observed row in Live work.
	if p.ExternalID != "" && h.isManagedChatSession(ctx, workerID, p.ExternalID) {
		return
	}

	// Every external session is a row: syred reports only root agent processes (an agent
	// started under another is a node of that row's tree, docs/design/activity.md).
	status := protocol.TaskStatusIdle
	switch p.Status {
	case protocol.ChatStatusWorking:
		status = protocol.TaskStatusRunning
	case protocol.ChatStatusAwaitingDecision:
		status = protocol.TaskStatusWaitingInput
	case protocol.ChatStatusDone:
		status = protocol.TaskStatusCompleted
	case protocol.ChatStatusFailed:
		status = protocol.TaskStatusFailed
	case protocol.ChatStatusReady, protocol.ChatStatusIdle, protocol.ChatStatusStarting, protocol.ChatStatusCanceled,
		protocol.ChatStatusSuspended, protocol.ChatStatusReleased, protocol.ChatStatusDormant, "":
		// Ready and idle are idle; the others are not reported for an observed session.
	}

	var prevTask store.Task
	var hasPrevTask bool
	if !protocol.IsTerminalTaskStatus(status) {
		if prev, err := h.store.GetExternalTask(ctx, workerID, p.ExternalID); err == nil {
			if !externalReopens(prev, p) {
				return // it ended, and nothing new happened since: it stays ended
			}
			prevTask, hasPrevTask = prev, true
		}
	}

	// An idle report that leaves the task's open prose question open (a report of the same
	// reply, or a hook's, which carries no reply) keeps the task waiting_input.
	if p.Status == protocol.ChatStatusIdle && !p.Reset && hasPrevTask && h.questions != nil &&
		h.questions.ObservedIdleKeepsWaiting(ctx, prevTask.ID, p.LastReplyTail, externalNewWork(prevTask.Status, p)) {
		status = protocol.TaskStatusWaitingInput
	}

	gitJSON := ""
	if len(p.ChangedFiles) > 0 {
		if b, err := json.Marshal(protocol.GitSummary{DirtyFiles: p.ChangedFiles}, protocol.JSONOptions); err == nil {
			gitJSON = string(b)
		}
	}
	projectID := store.DefaultProjectID
	repoID := ""
	if repo, ok := h.repoForPath(ctx, workerID, p.Cwd); ok {
		repoID = repo.ID
		if pid, ok := repo.UnambiguousProjectID(); ok {
			projectID = pid
		}
	}
	continuedIn := ""
	if p.ContinuedIn != "" {
		if next, err := h.store.GetExternalTask(ctx, workerID, p.ContinuedIn); err == nil {
			continuedIn = next.ID
		}
	}
	t := store.Task{
		ContinuedInTaskID: continuedIn,
		ExternalID:        p.ExternalID,
		WorkerID:          workerID,
		ProjectID:         projectID,
		RepoID:            repoID,
		Agent:             p.Agent,
		Model:             p.Model,
		SessionKind:       "chat",
		Workdir:           p.Cwd,
		EffectiveDir:      p.Cwd,
		Branch:            p.Branch,
		Client:            p.Client,
		Mode:              protocol.TaskModeInteractive,
		Origin:            protocol.TaskOriginExternal,
		PermissionMode:    protocol.PermissionFullAccess,
		Status:            status,
		Title:             p.Title,
		Summary:           p.Summary,
		GitSummaryJSON:    gitJSON,
		// Observed sessions change state on their own: the agent (or its user) drives them.
		Cause: &store.Cause{Actor: store.ActorAgent, Source: "observed:" + string(p.Source), Confidence: store.ConfidenceLikely},
	}
	taskID, prev, err := h.store.UpsertExternalTask(ctx, t, conversationChange(p))
	if err != nil {
		h.logger.Warn("record external session", "worker_id", workerID, "external_id", p.ExternalID, "err", err)
		return
	}
	if len(p.ChangedFiles) > 0 {
		ev := store.TaskEvent{
			TaskID:    taskID,
			Kind:      "file_edit",
			Message:   "Modified " + strings.Join(p.ChangedFiles, ", "),
			CreatedAt: time.Now().UTC(),
		}
		if id, err := h.store.AppendEvent(ctx, ev); err == nil {
			ev.ID = id
		}
		h.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
	}
	var activeChanged bool
	var askingQuestion store.Question
	var hasAskingQuestion bool
	if updated, err := h.store.GetTask(ctx, taskID); err == nil {
		if h.questions != nil {
			newWork := externalNewWork(prev, p)
			switch {
			case conversationChange(p) != store.ConversationSame || status == protocol.TaskStatusRunning || protocol.IsTerminalTaskStatus(status):
				// Another conversation (/clear, /resume), work after the question, or the
				// session's end: what it asked no longer waits.
				h.questions.CloseObservedQuestions(ctx, taskID, "external session moved on")
			case p.Status == protocol.ChatStatusAwaitingDecision:
				askingQuestion, hasAskingQuestion = h.questions.SyncObservedPrompt(ctx, updated, p.Account, textutil.FirstNonBlank(p.Waiting, p.Summary), p.PendingCall, p.LastReplyTail, newWork)
			case p.Status == protocol.ChatStatusIdle:
				askingQuestion, hasAskingQuestion = h.questions.SyncObservedIdle(ctx, updated, p.Account, p.LastReplyTail, newWork)
				if hasAskingQuestion && updated.Status != protocol.TaskStatusWaitingInput {
					if promoted, serr := h.setTaskStatus(ctx, taskID, protocol.TaskStatusWaitingInput, updated.Summary, "", nil, *t.Cause); serr == nil {
						updated = promoted
					}
				}
			}
		}
		if prev != updated.Status {
			h.recordTaskTransition(ctx, updated, prev, *t.Cause, "")
			activeChanged = externalStatusActive(prev) != externalStatusActive(updated.Status)
		}
		h.broadcastFleetUpdate(protocol.FleetKindTask, updated)
		h.observed.OnAdoptCheck(taskID, updated.Status)
	}
	if hasAskingQuestion {
		h.setActivity(protocol.SessionActivity{
			TaskID:   taskID,
			WorkerID: workerID,
			State:    protocol.ActivityAsking,
			Label:    textutil.Clip(askingQuestion.Prompt, 160),
			Coarse:   true,
			Source:   protocol.ActivitySourceHub,
			At:       time.Now().UTC(),
		})
	} else if a, ok := externalActivity(taskID, workerID, p); ok {
		h.setActivity(a)
	}
	if activeChanged && workerID != "" {
		h.refreshWorkerActive(ctx, workerID)
	}
}

// externalNewWork reports whether observed report p follows new work in its session: the
// session was running (prev is its task's status before the report), or the report
// carries new activity. What such a report asks is new; without it, the report repeats
// what the session already showed.
func externalNewWork(prev protocol.TaskStatus, p protocol.ExternalSessionPayload) bool {
	return prev == protocol.TaskStatusRunning || p.Activity == protocol.ActivityNew
}

// conversationChange says whether an observed report still describes the conversation
// its row showed: Reset when the row's process moved to another (/clear, /resume); a
// ready report's conversation has taken no prompt, so nothing the row shows is its own
// (as when syred restarted after a /clear it didn't see). Only a switch restarts the
// row's start: a row is ready on every report until its first prompt.
func conversationChange(p protocol.ExternalSessionPayload) store.ConversationChange {
	switch {
	case p.Reset:
		return store.ConversationSwitched
	case p.Status == protocol.ChatStatusReady:
		return store.ConversationUnused
	}
	return store.ConversationSame
}

func externalStatusActive(status protocol.TaskStatus) bool {
	return status == protocol.TaskStatusRunning || status == protocol.TaskStatusWaitingInput
}

// refreshWorkerActive broadcasts an updated worker view with fresh active session count
// and wakes queued automatic work if the machine can now admit it.
func (h *Hub) refreshWorkerActive(ctx context.Context, workerID string) {
	if h.store == nil || workerID == "" {
		return
	}
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindWorker, toWorkerView(w, h.slotUse(ctx)[workerID], h.WorkerMetrics(workerID)))
	h.rescheduleIfAdmitted(ctx, w)
}

// isManagedChatSession reports whether a non-released agent chat on workerID already
// owns externalID (its agent_session_id). Released chats hand ownership back to the
// user's CLI/observer, so they do not suppress external reports.
func (h *Hub) isManagedChatSession(ctx context.Context, workerID, externalID string) bool {
	if h.store == nil || workerID == "" || externalID == "" {
		return false
	}
	sessions, err := h.store.ListChatSessionsByWorker(ctx, workerID)
	if err != nil {
		return false
	}
	for _, cs := range sessions {
		if cs.Backend == store.ChatBackendAgent && cs.AgentSessionID == externalID && cs.Status != protocol.ChatStatusReleased {
			return true
		}
	}
	return false
}

func metaInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return 0
	}
}

// externalReopens reports whether a live report p may move the discovered session prev
// out of an ended status. A session that ended by its own report (its agent exited) comes
// back only with new work in it (a prompt or a step written since): a restarted worker
// reading its old records again must not reopen it. One the hub ended itself (its worker
// disconnected or reconnected) comes back whenever the worker reports it still open.
func externalReopens(prev store.Task, p protocol.ExternalSessionPayload) bool {
	if !protocol.IsTerminalTaskStatus(prev.Status) {
		return true
	}
	if p.Source != protocol.ObservedSourceTranscript || p.Activity == protocol.ActivityNew {
		return true
	}
	return prev.Cause == nil || !strings.HasPrefix(prev.Cause.Source, "observed:")
}
