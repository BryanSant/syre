package controller

import (
	"context"
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func (h *Hub) handleExternalSession(ctx context.Context, workerID string, p protocol.ExternalSessionPayload) {
	// A non-released managed chat on this worker already owns this agent session:
	// ignore observer reports for it (e.g. after a syred restart wipes its in-memory
	// ManagedSet) so we never create or reopen a duplicate observed row in Live work.
	if p.ExternalID != "" && h.isManagedChatSession(ctx, workerID, p.ExternalID) {
		return
	}

	// Resolve parent session if syred detected this session inside another session's
	// process tree. Transcript-less children fold into the parent's Subagents (orbiting
	// dots) instead of creating standalone untitled T-XXXXX tasks; transcript-backed
	// children stay real sessions linked via ParentTaskID.
	parentTaskID := ""
	if p.ParentExternalID != "" {
		if parent, err := h.store.GetExternalTask(ctx, workerID, p.ParentExternalID); err == nil {
			if !p.HasTranscript {
				h.updateFoldedSubagent(parent, workerID, p)
				return
			}
			parentTaskID = parent.ID
		}
	}

	status := protocol.TaskStatusIdle
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "working", "running":
		status = protocol.TaskStatusRunning
	case "idle":
		status = protocol.TaskStatusIdle
	case "awaiting_decision", "waiting_input":
		status = protocol.TaskStatusWaitingInput
	case "done", "completed":
		status = protocol.TaskStatusCompleted
	case "fail", "failed":
		status = protocol.TaskStatusFailed
	}

	if !protocol.IsTerminalTaskStatus(status) {
		if prev, err := h.store.GetExternalTask(ctx, workerID, p.ExternalID); err == nil && !externalReopens(prev, p) {
			return // it ended, and nothing new happened since: it stays ended
		}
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
	t := store.Task{
		ExternalID:     p.ExternalID,
		WorkerID:       workerID,
		ProjectID:      projectID,
		RepoID:         repoID,
		Agent:          p.Agent,
		Model:          p.Model,
		SessionKind:    "chat",
		Workdir:        p.Cwd,
		EffectiveDir:   p.Cwd,
		Branch:         p.Branch,
		Client:         p.Client,
		ParentTaskID:   parentTaskID,
		Mode:           protocol.TaskModeInteractive,
		Origin:         protocol.TaskOriginExternal,
		PermissionMode: store.PermissionFullAccess,
		Status:         status,
		Title:          p.Title,
		Summary:        p.Summary,
		GitSummaryJSON: gitJSON,
		// Observed sessions change state on their own: the agent (or its user) drives them.
		Cause: &store.Cause{Actor: store.ActorAgent, Source: "observed:" + p.Source, Confidence: store.ConfidenceLikely},
	}
	taskID, prev, err := h.store.UpsertExternalTask(ctx, t)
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
		h.broadcastFleetUpdate("event", ev)
	}
	if updated, err := h.store.GetTask(ctx, taskID); err == nil {
		if prev != updated.Status {
			h.recordTaskTransition(ctx, updated, prev, *t.Cause, "")
		}
		h.broadcastFleetUpdate("task", updated)
		h.onExternalSessionAdoptCheck(taskID, updated.Status)
	}
	if a, ok := externalActivity(taskID, workerID, p); ok {
		h.setActivity(a)
	}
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
	if p.Source != "transcript" || p.Activity == protocol.ActivityNew {
		return true
	}
	return prev.Cause == nil || !strings.HasPrefix(prev.Cause.Source, "observed:")
}

// foldedSubagentState maps an external child session's status to a SubagentActivity
// state, or "" when the child is no longer active (idle/done/failed -> remove dot).
func foldedSubagentState(p protocol.ExternalSessionPayload) string {
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "working", "running":
		if p.Tool != "" {
			return protocol.ActivityWorking
		}
		if strings.EqualFold(p.Event, "PostToolUse") || strings.EqualFold(p.Event, "UserPromptSubmit") {
			return protocol.ActivityThinking
		}
		return protocol.ActivityWorking
	case "awaiting_decision", "waiting_input":
		return protocol.ActivityAsking
	default:
		return ""
	}
}

// foldedJobPrefix starts the ID of a folded child session's sub-agent and job.
const foldedJobPrefix = "ext:"

// updateFoldedSubagent folds a transcript-less child session into its parent task's
// activity: a SessionActivity.Subagents entry (an orbiting dot on the parent's spinner)
// and an agent job in SessionActivity.Jobs (a row in the jobs dock). Both go once the
// child finishes or goes idle.
func (h *Hub) updateFoldedSubagent(parent store.Task, workerID string, p protocol.ExternalSessionPayload) {
	subID := foldedJobPrefix + p.ExternalID
	state := foldedSubagentState(p)
	now := time.Now().UTC()

	a, ok := h.sessionActivity("task:" + parent.ID)
	if !ok {
		if state == "" {
			return
		}
		a = protocol.SessionActivity{
			TaskID:   parent.ID,
			WorkerID: workerID,
			State:    protocol.ActivityWorking,
			Coarse:   true,
			Source:   protocol.ActivitySourcePassive,
		}
		if parent.Status != protocol.TaskStatusRunning {
			a.State = protocol.ActivityDone
		}
	}

	next := make([]protocol.SubagentActivity, 0, len(a.Subagents)+1)
	var existingSince time.Time
	for _, s := range a.Subagents {
		if s.ID == subID {
			existingSince = s.Since
			continue
		}
		next = append(next, s)
	}
	jobs := make([]protocol.BackgroundJob, 0, len(a.Jobs)+1)
	var prevJob *protocol.BackgroundJob
	for _, j := range a.Jobs {
		if j.ID == subID {
			prevJob = &j
			continue
		}
		jobs = append(jobs, j)
	}
	if state != "" {
		if existingSince.IsZero() {
			existingSince = now
		}
		title := oneLine(firstNonEmpty(p.Title, p.Agent), 80)
		label := oneLine(firstNonEmpty(p.Waiting, p.Summary, p.Tool), 160)
		next = append(next, protocol.SubagentActivity{
			ID:    subID,
			Title: title,
			State: state,
			Label: label,
			Since: existingSince,
		})
		if len(next) > protocol.MaxSubagents {
			next = next[len(next)-protocol.MaxSubagents:]
		}
		job := protocol.BackgroundJob{
			ID:        subID,
			Kind:      protocol.JobAgent,
			Title:     title,
			State:     state,
			Label:     label,
			StartedAt: existingSince,
			Since:     now,
			Source:    protocol.JobSourceProcess,
		}
		if prevJob != nil && prevJob.State == state {
			job.Since = prevJob.Since
		}
		jobs = append(jobs, job)
		if len(jobs) > protocol.MaxJobs {
			jobs = jobs[len(jobs)-protocol.MaxJobs:]
		}
	}
	a.WorkerID = workerID
	a.Subagents = next
	a.Jobs = jobs
	a.At = now
	h.storeActivity(a, false)
}

// withFoldedJobs returns jobs (a worker's report for a session) with the folded child
// sessions' jobs the hub keeps on the session's activity, which no worker report carries.
func withFoldedJobs(jobs, prev []protocol.BackgroundJob) []protocol.BackgroundJob {
	for _, j := range prev {
		if strings.HasPrefix(j.ID, foldedJobPrefix) && len(jobs) < protocol.MaxJobs {
			jobs = append(jobs, j)
		}
	}
	return jobs
}
