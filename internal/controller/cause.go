package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The hub's side of the cause model (internal/cause): recording transitions with their
// causes, and attributing what workers report.

// --- recording -------------------------------------------------------------------------

// recordFleetEvent persists e, pushes it to browsers as fleet.update "fleet_event" and
// hands notable events to delivery (orchestrator notifications and agent notes).
func (h *Hub) recordFleetEvent(ctx context.Context, e store.FleetEvent) store.FleetEvent {
	if h == nil || h.store == nil {
		return e
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	if e.Cause.IsZero() {
		e.Cause = cause.From(ctx)
	}
	id, err := h.store.AppendFleetEvent(context.WithoutCancel(ctx), e)
	if err != nil {
		h.logger.Warn("record fleet event failed", "kind", e.Kind, "err", err)
		return e
	}
	e.ID = id
	h.broadcastFleetUpdate(protocol.FleetKindFleetEvent, e)
	h.deliverFleetEvent(e)
	return e
}

// setTaskStatus updates a task's status with its cause, records the transition in the
// fleet timeline when the status changed, broadcasts the task and wakes waiters when it
// became terminal. It returns the updated task.
func (h *Hub) setTaskStatus(ctx context.Context, id string, status protocol.TaskStatus, summary, gitJSON string, exitCode *int, causedBy store.Cause) (store.Task, error) {
	ctx = context.WithoutCancel(ctx)
	if causedBy.IsZero() {
		causedBy = cause.From(ctx)
	}
	prev, err := h.store.UpdateTaskStatus(ctx, id, status, summary, gitJSON, exitCode, causedBy)
	if err != nil {
		return store.Task{}, err
	}
	t, err := h.store.GetTask(ctx, id)
	if err != nil {
		return store.Task{}, err
	}
	if prev != status {
		h.recordTaskTransition(ctx, t, prev, causedBy, summary)
	}
	h.broadcastFleetUpdate(protocol.FleetKindTask, t)
	if prev != status && t.Status == protocol.TaskStatusRunning {
		h.startOrchestratorIssueTask(ctx, t)
	}
	if protocol.IsTerminalTaskStatus(t.Status) {
		if !protocol.IsTerminalTaskStatus(prev) {
			// However it ended (the worker's report, a cancel, the reaper), a direct
			// session moves its issue on (direct_issue.go).
			h.endDirectIssueSession(ctx, t)
			if !h.finishOrchestratorIssueTask(ctx, t) {
				h.pulseTaskTransition(ctx, t)
			}
			// A chat-backed task frees its machine slot (slotUse) without a task.status
			// from the daemon, which kicks the scheduler for PTY tasks.
			if isChatTask(t) {
				h.kickScheduler()
			}
		}
		h.closeTaskMCP(t.ID)
		h.notifyTaskDone(t)
	} else if prev != status && t.Status == protocol.TaskStatusWaitingInput {
		h.pulseTaskTransition(ctx, t)
	}
	return t, nil
}

// recordTaskTransition records a task status change in the fleet timeline.
func (h *Hub) recordTaskTransition(ctx context.Context, t store.Task, from protocol.TaskStatus, causedBy store.Cause, detail string) {
	label := t.SID
	if label == "" {
		label = t.ID
	}
	msg := fmt.Sprintf("Task %s (%s) %s → %s by %s", label, t.Agent, statusLabel(string(from)), statusLabel(string(t.Status)), cause.DescribeActor(causedBy))
	if d := strings.TrimSpace(detail); d != "" && len(d) < 200 {
		msg += ": " + d
	}
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindStatus, Action: "task", Cause: causedBy,
		WorkerID: t.WorkerID, TaskID: t.ID, ChatID: t.ParentChatID,
		FromStatus: string(from), ToStatus: string(t.Status), Summary: msg,
	})
	h.pushTaskTransition(t, from)
}

// recordChatTransition records a chat status change in the fleet timeline.
func (h *Hub) recordChatTransition(ctx context.Context, cs store.ChatSession, from protocol.ChatStatus, causedBy store.Cause) {
	h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindStatus, Action: "chat", Cause: causedBy,
		WorkerID: cs.WorkerID, ChatID: cs.ID, FromStatus: string(from), ToStatus: string(cs.Status),
		Summary: fmt.Sprintf("Chat %s (%s) %s → %s by %s", cs.SID, cs.Title, statusLabel(string(from)), statusLabel(string(cs.Status)), cause.DescribeActor(causedBy)),
	})
	h.pushChatTransition(cs, from)
}

func statusLabel(s string) string {
	if s == "" {
		return "new"
	}
	return s
}

// taskCauseForWorkerStatus attributes a status a worker reported for t: the pending cause
// of an intervention in flight (cancel, suspend, resume), else the agent for an agent
// task that ended by itself, the user for a terminal they exited, or the worker.
func (h *Hub) taskCauseForWorkerStatus(t store.Task, status protocol.TaskStatus, exitCode *int) store.Cause {
	if c, ok := h.takePendingCause(t.ID, status); ok {
		return c
	}
	switch {
	case status == protocol.TaskStatusCompleted && t.Agent == "shell":
		return store.Cause{Actor: store.ActorUser, Source: store.SourceTerminal, Confidence: store.ConfidenceLikely}
	case status == protocol.TaskStatusCompleted:
		return store.Cause{Actor: store.ActorAgent, Source: "worker", ActorID: t.ID, Confidence: store.ConfidenceHigh}
	case status == protocol.TaskStatusFailed && exitCode != nil && *exitCode > 0:
		return store.Cause{Actor: store.ActorAgent, Source: "worker", ActorID: t.ID, Confidence: store.ConfidenceLikely}
	case status == protocol.TaskStatusWaitingInput:
		return store.Cause{Actor: store.ActorAgent, Source: "worker", ActorID: t.ID, Confidence: store.ConfidenceHigh}
	}
	return cause.Worker
}

// pendingCause remembers the cause of an intervention sent to a worker until the worker
// reports the resulting status: a task's (keyed by its id) or a chat's (keyed
// "chat:"+its id).
type pendingCause struct {
	cause  store.Cause
	status string // the status the intervention leads to: a protocol.TaskStatus or ChatStatus
	at     time.Time
}

const pendingCauseTTL = 10 * time.Minute

func (h *Hub) setPendingCause(taskID string, status protocol.TaskStatus, c store.Cause) {
	h.putPendingCause(taskID, string(status), c)
}

func (h *Hub) setChatPendingCause(chatID string, status protocol.ChatStatus, c store.Cause) {
	h.putPendingCause("chat:"+chatID, string(status), c)
}

func (h *Hub) putPendingCause(key, status string, c store.Cause) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pendingCauses == nil {
		h.pendingCauses = map[string]pendingCause{}
	}
	h.pendingCauses[key] = pendingCause{cause: c, status: status, at: time.Now()}
}

// takePendingCause takes the cause pending for taskID when status is what it leads to.
func (h *Hub) takePendingCause(taskID string, status protocol.TaskStatus) (store.Cause, bool) {
	return h.takePendingCauseIf(taskID, func(pending string) bool {
		want := protocol.TaskStatus(pending)
		return want == status ||
			// A cancel ends the task as canceled or failed; a resume returns it to any live status.
			(want == protocol.TaskStatusCanceled && protocol.IsTerminalTaskStatus(status)) ||
			(want == protocol.TaskStatusRunning && !protocol.IsTerminalTaskStatus(status) && status != protocol.TaskStatusSuspended)
	})
}

// takeChatPendingCause takes the cause pending for chatID when status is what it leads to.
func (h *Hub) takeChatPendingCause(chatID string, status protocol.ChatStatus) (store.Cause, bool) {
	return h.takePendingCauseIf("chat:"+chatID, func(pending string) bool { return protocol.ChatStatus(pending) == status })
}

func (h *Hub) takePendingCauseIf(key string, match func(pending string) bool) (store.Cause, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	pc, ok := h.pendingCauses[key]
	if !ok {
		return store.Cause{}, false
	}
	if time.Since(pc.at) > pendingCauseTTL {
		delete(h.pendingCauses, key)
		return store.Cause{}, false
	}
	if !match(pc.status) {
		return store.Cause{}, false
	}
	delete(h.pendingCauses, key)
	return pc.cause, true
}

// chatEventCause attributes the chat status change an event makes.
func (h *Hub) chatEventCause(ctx context.Context, cs store.ChatSession, ev protocol.AgentChatEvent, o hubchat.EmitOpts) store.Cause {
	if o.Cause != nil {
		return *o.Cause
	}
	if c, ok := h.takeChatPendingCause(cs.ID, cs.Status); ok {
		return c
	}
	if !o.FromMachine() {
		// Hub-generated events (the user's message, ask_user questions, refusals) carry
		// the caller's cause.
		return cause.From(ctx)
	}
	agent := store.Cause{Actor: store.ActorAgent, Source: "worker", ActorID: cs.ID, Confidence: store.ConfidenceHigh}
	switch ev.Kind {
	case protocol.EventTurnEnd, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventSessionReady:
		return agent
	case protocol.EventStatus:
		if ev.Status == protocol.ChatStatusWorking || ev.Status == protocol.ChatStatusAwaitingDecision {
			return agent
		}
	case protocol.EventMessageDelta, protocol.EventMessage, protocol.EventThoughtDelta, protocol.EventToolCall,
		protocol.EventPlan, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
		protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return cause.Worker
}
