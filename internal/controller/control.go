package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// interventionPart is the Hub state of interventions: operator commands, break-glass
// blocks, recent actions and the dangling-shell policy.
type interventionPart struct {
	// operatorCommands de-duplicates worker.operator_command reports by command id.
	operatorCommands seenCommands
	blocks           blockLog
	recent           recentActions
	// shellPolicy is the dangling-shell remedy state (shell_policy.go), applied every
	// ShellPolicyEvery (0 disables the loop) on the shellNow clock.
	shellPolicy      shellPolicyState
	ShellPolicyEvery time.Duration
	shellNow         func() time.Time
}

// init sets the shell policy's interval and clock, registers the operator command and
// process exit reports, and registers a chat's human-control MCP tools.
func (p *interventionPart) init(h *Hub) {
	p.ShellPolicyEvery = shellPolicyEvery
	p.shellNow = time.Now
	h.dispatch.Handle(protocol.MsgOperatorCommand, h.onConn(h.onOperatorCommand))
	h.dispatch.Handle(protocol.MsgProcessExit, h.onConn(h.onProcessExit))
	h.addChatTools(func(srv *mcp.Server, c chatMCPContext) { h.addChatControlTools(srv, c.cs, c.control) })
}

// start runs the loop for shells left running by finished sessions: remind, ask or stop
// (shell_policy.go).
func (*interventionPart) start(h *Hub) { h.goBackground(h.shellPolicyLoop) }

// stop flushes the in-progress blocks bucket, so it is kept across a restart.
func (*interventionPart) stop(ctx context.Context, h *Hub) { h.flushBlocks(ctx) }

// Interventions (PRD §5.8a): suspend/resume, veto, machine drain / suspend all / stop all
// and fleet-wide Pause everything. Every one is attributed (cause model), recorded in
// the fleet timeline and, when the user did it without an agent asking, places a hold.

// Audit actions for interventions.
const (
	AuditSuspend     = "task.suspend"
	AuditResume      = "task.resume"
	AuditVeto        = "veto"
	AuditDrain       = "worker.drain"
	AuditSuspendAll  = "worker.suspend_all"
	AuditResumeAll   = "worker.resume_all"
	AuditStopAll     = "worker.stop_all"
	AuditStopChat    = "chat.stop"
	AuditStopProject = "project.stop"
	AuditStopFleet   = "fleet.stop"
	AuditPause       = "fleet.pause"
	AuditUnpause     = "fleet.resume"
)

// fleetPauseSetting persists the Pause everything state (store.FleetPause JSON).
const fleetPauseSetting = "fleet_pause"

// errFleetPaused is returned to automatic dispatch while everything is paused.
var errFleetPaused = errors.New("syre is paused: the user paused everything, so no new work is dispatched. " +
	"Do not retry; ask the user (ask_user) whether to wait or resume")

// Veto reasons.
var vetoReasons = map[string]string{
	"wrong_approach": "wrong approach",
	"wrong_machine":  "wrong machine",
	"not_now":        "not now",
	"dangerous":      "dangerous",
	"other":          "other",
}

// recordIntervention records an intervention in the fleet timeline.
func (h *Hub) recordIntervention(ctx context.Context, causedBy store.Cause, action, workerID, taskID, chatID, summary string) store.FleetEvent {
	return h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindAction, Action: action, Cause: causedBy,
		WorkerID: workerID, TaskID: taskID, ChatID: chatID, Summary: summary,
	})
}

// --- fleet pause ---------------------------------------------------------------------------

func (h *Hub) fleetPause(ctx context.Context) store.FleetPause {
	raw, _, err := h.store.GetSetting(ctx, fleetPauseSetting)
	if err != nil {
		return store.FleetPause{}
	}
	var p store.FleetPause
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &p)
	}
	return p
}

// fleetPaused reports whether Pause everything is on.
func (h *Hub) fleetPaused(ctx context.Context) bool { return h.fleetPause(ctx).Paused }

func (h *Hub) saveFleetPause(ctx context.Context, p store.FleetPause) error {
	b, err := json.Marshal(p, protocol.JSONOptions)
	if err != nil {
		return err
	}
	return h.store.SetSettings(context.WithoutCancel(ctx), map[string]string{fleetPauseSetting: string(b)})
}

// PauseEverything stops all dispatching and suspends every running managed session
// (tasks and agent chats mid-turn). Resume restores only what the pause suspended.
func (h *Hub) PauseEverything(ctx context.Context) (fleetapi.FleetPauseState, error) {
	causedBy := cause.From(ctx)
	cur := h.fleetPause(ctx)
	if cur.Paused {
		return fleetapi.FleetPauseState{FleetPause: cur}, nil
	}
	now := time.Now().UTC()
	p := store.FleetPause{Paused: true, PausedAt: &now, PausedBy: causedBy.ActorID}
	if p.PausedBy == "" {
		p.PausedBy = cause.DescribeActor(causedBy)
	}
	if err := h.saveFleetPause(ctx, p); err != nil {
		return fleetapi.FleetPauseState{}, err
	}
	affected := 0
	tasks, chats := h.liveSessions(ctx, "")
	for _, t := range tasks {
		if suspendable(t) {
			if _, err := h.suspendTask(ctx, t, store.SuspendedByPause); err == nil {
				affected++
			}
		}
	}
	for _, cs := range chats {
		if cs.Status.Busy() {
			if _, err := h.suspendChat(ctx, cs, store.SuspendedByPause); err == nil {
				affected++
			}
		}
	}
	h.recordIntervention(ctx, causedBy, "pause", "", "", "",
		fmt.Sprintf("%s paused everything: dispatching stopped and %d running session(s) suspended", textutil.Capitalize(cause.DescribeActor(causedBy)), affected))
	h.recordAudit(ctx, store.AuditEvent{Action: AuditPause, Message: fmt.Sprintf("Paused everything (%d sessions suspended)", affected)})
	h.broadcastFleetUpdate(protocol.FleetKindPause, p)
	h.broadcastAutopilotUpdate(ctx)
	return fleetapi.FleetPauseState{FleetPause: p, Affected: affected}, nil
}

// ResumeEverything turns Pause everything off and resumes what it suspended (sessions
// the user suspended individually stay suspended).
func (h *Hub) ResumeEverything(ctx context.Context) (fleetapi.FleetPauseState, error) {
	causedBy := cause.From(ctx)
	if err := h.saveFleetPause(ctx, store.FleetPause{}); err != nil {
		return fleetapi.FleetPauseState{}, err
	}
	affected := 0
	// A task the pause asked to suspend may still be running if the worker never
	// confirmed; resumeTask clears its marker so it isn't resumed by surprise later.
	tasks, chats := h.liveSessions(ctx, "")
	for _, t := range tasks {
		if t.SuspendedBy == store.SuspendedByPause {
			if _, err := h.resumeTask(ctx, t); err == nil {
				affected++
			}
		}
	}
	for _, cs := range chats {
		if cs.SuspendedBy == store.SuspendedByPause {
			if _, err := h.resumeChat(ctx, cs); err == nil {
				affected++
			}
		}
	}
	h.recordIntervention(ctx, causedBy, "unpause", "", "", "",
		fmt.Sprintf("%s resumed everything: dispatching restarted and %d session(s) resumed", textutil.Capitalize(cause.DescribeActor(causedBy)), affected))
	h.recordAudit(ctx, store.AuditEvent{Action: AuditUnpause, Message: fmt.Sprintf("Resumed everything (%d sessions resumed)", affected)})
	h.broadcastFleetUpdate(protocol.FleetKindPause, store.FleetPause{})
	h.broadcastAutopilotUpdate(ctx)
	h.kickScheduler()
	return fleetapi.FleetPauseState{Affected: affected}, nil
}

// StopEverything stops all dispatching (like Pause everything) and gracefully stops
// every active managed session (tasks and agent chats) across the fleet with graceS,
// instead of suspending them.
func (h *Hub) StopEverything(ctx context.Context, graceS int) (fleetapi.FleetPauseState, error) {
	graceS = protocol.NormalizeStopGraceS(graceS)
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	now := time.Now().UTC()
	p := store.FleetPause{Paused: true, PausedAt: &now, PausedBy: causedBy.ActorID}
	if p.PausedBy == "" {
		p.PausedBy = cause.DescribeActor(causedBy)
	}
	if err := h.saveFleetPause(ctx, p); err != nil {
		return fleetapi.FleetPauseState{}, err
	}
	affected := 0
	tasks, chats := h.liveSessions(ctx, "")
	for _, t := range tasks {
		if _, err := h.cancelTaskWithGrace(ctx, t.ID, "stop everything", graceS); err == nil {
			affected++
		}
	}
	for _, cs := range chats {
		if cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended {
			if _, err := h.stopChatWithGrace(ctx, cs, graceS, false); err == nil {
				affected++
			}
		}
	}
	msg := fmt.Sprintf("%s stopped everything: dispatching stopped and %d active session(s) stopped (grace %ds)",
		textutil.Capitalize(cause.DescribeActor(causedBy)), affected, graceS)
	h.recordIntervention(ctx, causedBy, "stop_fleet", "", "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{
		Action:   AuditStopFleet,
		Message:  msg,
		MetaJSON: audit.Meta(map[string]any{"affected": affected, "grace_s": graceS}),
	})
	h.broadcastFleetUpdate(protocol.FleetKindPause, p)
	h.broadcastAutopilotUpdate(ctx)
	return fleetapi.FleetPauseState{FleetPause: p, Affected: affected, GraceS: graceS}, nil
}

// --- tasks ---------------------------------------------------------------------------------

// suspendable reports whether a task has a live, managed process tree to freeze.
func suspendable(t store.Task) bool {
	if t.Origin == protocol.TaskOriginExternal || t.WorkerID == "" {
		return false
	}
	switch t.Status {
	case protocol.TaskStatusRunning, protocol.TaskStatusIdle, protocol.TaskStatusWaitingInput, protocol.TaskStatusAssigned:
		return true
	case protocol.TaskStatusQueued, protocol.TaskStatusSuspended, protocol.TaskStatusCompleted, protocol.TaskStatusFailed, protocol.TaskStatusCanceled:
	}
	return false
}

// SuspendTask freezes a task's process tree (user action).
func (h *Hub) SuspendTask(ctx context.Context, taskID string) (fleetapi.ActionResult, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	return h.suspendTask(ctx, t, store.SuspendedByUser)
}

func (h *Hub) suspendTask(ctx context.Context, t store.Task, by string) (fleetapi.ActionResult, error) {
	if t.Status == protocol.TaskStatusSuspended {
		return fleetapi.ActionResult{OK: true, TaskID: t.ID, TaskSID: t.SID, Status: t.Status}, nil
	}
	if !suspendable(t) {
		return fleetapi.ActionResult{}, fmt.Errorf("task %s is %s: only running managed sessions can be suspended", t.SID, t.Status)
	}
	causedBy := cause.From(ctx)
	h.mu.RLock()
	wc := h.workerForTaskLocked(t.ID)
	h.mu.RUnlock()
	if wc == nil {
		return fleetapi.ActionResult{}, fmt.Errorf("the worker running task %s is not connected", t.SID)
	}
	if err := h.store.SetTaskSuspendedBy(ctx, t.ID, by); err != nil {
		return fleetapi.ActionResult{}, err
	}
	h.setPendingCause(t.ID, protocol.TaskStatusSuspended, causedBy)
	if !h.sendWorkerJSON(wc, protocol.MsgTaskSuspend, protocol.TaskSuspendPayload{TaskID: t.ID}) {
		_ = h.store.SetTaskSuspendedBy(ctx, t.ID, "")
		return fleetapi.ActionResult{}, errors.New("worker send queue full")
	}
	if by == store.SuspendedByUser {
		defer h.beginDeliveryBatch()()
		where := h.workerLabel(ctx, t.WorkerID)
		h.recordIntervention(ctx, causedBy, "suspend", t.WorkerID, t.ID, t.ParentChatID,
			fmt.Sprintf("%s suspended task %s (%s) on %s", textutil.Capitalize(cause.DescribeActor(causedBy)), t.SID, t.Agent, where))
		h.recordAudit(ctx, store.AuditEvent{Action: AuditSuspend, WorkerID: t.WorkerID, TaskID: t.ID, Message: "Suspended the task's process tree"})
		h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeSession, workerID: t.WorkerID, taskID: t.ID,
			summary: fmt.Sprintf("The user suspended task %s on %s", t.SID, where)})
	}
	return fleetapi.ActionResult{OK: true, TaskID: t.ID, TaskSID: t.SID, Status: protocol.TaskStatusSuspended}, nil
}

// ResumeTask thaws a suspended task (user action) and releases its suspend hold.
func (h *Hub) ResumeTask(ctx context.Context, taskID string) (fleetapi.ActionResult, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	return h.resumeTask(ctx, t)
}

func (h *Hub) resumeTask(ctx context.Context, t store.Task) (fleetapi.ActionResult, error) {
	if t.Status != protocol.TaskStatusSuspended && t.SuspendedBy == "" {
		return fleetapi.ActionResult{OK: true, TaskID: t.ID, TaskSID: t.SID, Status: t.Status}, nil
	}
	causedBy := cause.From(ctx)
	h.mu.RLock()
	wc := h.workerForTaskLocked(t.ID)
	h.mu.RUnlock()
	if wc == nil {
		return fleetapi.ActionResult{}, fmt.Errorf("the worker running task %s is not connected", t.SID)
	}
	h.setPendingCause(t.ID, protocol.TaskStatusRunning, causedBy)
	if !h.sendWorkerJSON(wc, protocol.MsgTaskResume, protocol.TaskSuspendPayload{TaskID: t.ID}) {
		return fleetapi.ActionResult{}, errors.New("worker send queue full")
	}
	if t.Status != protocol.TaskStatusSuspended {
		// The worker never confirmed the suspension: just forget who asked for it.
		_ = h.store.SetTaskSuspendedBy(ctx, t.ID, "")
	}
	if t.SuspendedBy == store.SuspendedByUser {
		where := h.workerLabel(ctx, t.WorkerID)
		h.recordIntervention(ctx, causedBy, "resume", t.WorkerID, t.ID, t.ParentChatID,
			fmt.Sprintf("%s resumed task %s (%s) on %s", textutil.Capitalize(cause.DescribeActor(causedBy)), t.SID, t.Agent, where))
		h.recordAudit(ctx, store.AuditEvent{Action: AuditResume, WorkerID: t.WorkerID, TaskID: t.ID, Message: "Resumed the task's process tree"})
		h.releaseSessionHolds(ctx, t.ID, "", "resumed by the user")
	}
	return fleetapi.ActionResult{OK: true, TaskID: t.ID, TaskSID: t.SID, Status: protocol.TaskStatusRunning}, nil
}

// VetoTask cancels a task with a reason the orchestrator must remember.
func (h *Hub) VetoTask(ctx context.Context, taskID, reason, note string) (fleetapi.ActionResult, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	if t.Origin == protocol.TaskOriginExternal {
		return fleetapi.ActionResult{}, fmt.Errorf("task %s was started outside Syre: observed sessions cannot be vetoed", t.SID)
	}
	label, err := vetoLabel(reason)
	if err != nil {
		return fleetapi.ActionResult{}, err
	}
	defer h.beginDeliveryBatch()()
	res, err := h.cancelTask(ctx, t.ID, "veto: "+label)
	if err != nil {
		return res, err
	}
	what := fmt.Sprintf("task %s (%s on %s: %q)", t.SID, t.Agent, h.workerLabel(ctx, t.WorkerID), excerpt(t.Prompt, 160))
	h.recordVeto(ctx, reason, label, note, what, t.WorkerID, t.ID, t.ParentChatID, "project:"+t.ProjectID)
	return res, nil
}

func vetoLabel(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "other"
	}
	label, ok := vetoReasons[reason]
	if !ok {
		return "", fmt.Errorf("unknown veto reason %q (want wrong_approach, wrong_machine, not_now, dangerous or other)", reason)
	}
	return label, nil
}

// recordVeto stores a veto as orchestrator memory at the work's scope (project for now)
// and records it in the fleet timeline, which delivers it to the orchestrator.
func (h *Hub) recordVeto(ctx context.Context, reason, label, note, what, workerID, taskID, chatID, scope string) {
	defer h.beginDeliveryBatch()()
	causedBy := cause.From(ctx)
	text := fmt.Sprintf("The user vetoed %s — reason: %s", what, label)
	if n := strings.TrimSpace(note); n != "" {
		text += ` ("` + n + `")`
	}
	text += ". Don't retry the same approach without asking the user."
	key := "veto:" + time.Now().UTC().Format("20060102T150405.000")
	if err := h.store.UpsertMemory(context.WithoutCancel(ctx), store.MemoryEntry{
		Scope: scope, Key: key, Summary: text,
		MetaJSON: audit.Meta(map[string]any{"reason": reason, "note": note, "task_id": taskID, "chat_id": chatID, "worker_id": workerID}),
	}); err != nil {
		h.logger.Warn("store veto memory failed", "err", err)
	}
	ev := h.recordFleetEvent(ctx, store.FleetEvent{
		Kind: store.EventKindVeto, Action: reason, Cause: causedBy,
		WorkerID: workerID, TaskID: taskID, ChatID: chatID, Summary: text,
		MetaJSON: audit.Meta(map[string]any{"reason": reason, "note": note, "memory_scope": scope, "memory_key": key}),
	})
	// Tracked until the agent it is told to acknowledges it (vetoes.go).
	h.trackVeto(ctx, ev, reason, note)
	h.recordAudit(ctx, store.AuditEvent{Action: AuditVeto, WorkerID: workerID, TaskID: taskID, Message: text,
		MetaJSON: audit.Meta(map[string]any{"reason": reason, "chat_id": chatID})})
}

func excerpt(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// --- chats ---------------------------------------------------------------------------------

// SuspendChat freezes an agent chat's engine process tree (user action).
func (h *Hub) SuspendChat(ctx context.Context, chatID string) (store.ChatSession, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, err
	}
	return h.suspendChat(ctx, cs, store.SuspendedByUser)
}

// errChatControlUndelivered is a suspend or resume the chat's connected machine
// could not be sent; the chat's state is left as it was.
var errChatControlUndelivered = errors.New("could not reach the chat's machine; try again")

func (h *Hub) suspendChat(ctx context.Context, cs store.ChatSession, by string) (store.ChatSession, error) {
	if cs.Backend != store.ChatBackendAgent {
		return cs, errors.New("only agent chats can be suspended")
	}
	if cs.Status == protocol.ChatStatusSuspended {
		return cs, nil
	}
	causedBy := cause.From(ctx)
	if wc := h.workerConnFor(cs.WorkerID); wc != nil && !h.sendWorkerJSON(wc, protocol.MsgAgentChatSuspend, protocol.AgentChatSuspend{ChatID: cs.ID}) {
		return cs, errChatControlUndelivered
	}
	prev := cs.Status
	updated, _ := h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusSuspended,
		Text: "Suspended by " + cause.DescribeActor(causedBy)}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.SuspendedBy, s.SuspendedPrev = by, prev
		},
	})
	_ = updated
	if by == store.SuspendedByUser {
		defer h.beginDeliveryBatch()()
		h.recordIntervention(ctx, causedBy, "suspend", cs.WorkerID, "", cs.ID,
			fmt.Sprintf("%s suspended chat %s (%s) on %s", textutil.Capitalize(cause.DescribeActor(causedBy)), cs.SID, cs.Title, h.workerLabel(ctx, cs.WorkerID)))
		h.recordAudit(ctx, store.AuditEvent{Action: AuditSuspend, WorkerID: cs.WorkerID, Message: "Suspended chat " + cs.SID,
			MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID})})
		h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeSession, workerID: cs.WorkerID, chatID: cs.ID,
			summary: fmt.Sprintf("The user suspended chat %s (%s)", cs.SID, cs.Title)})
	}
	return h.store.GetChatSession(ctx, cs.ID)
}

// ResumeChat thaws a suspended chat (user action) and releases its suspend hold.
func (h *Hub) ResumeChat(ctx context.Context, chatID string) (store.ChatSession, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, err
	}
	return h.resumeChat(ctx, cs)
}

func (h *Hub) resumeChat(ctx context.Context, cs store.ChatSession) (store.ChatSession, error) {
	if cs.Status != protocol.ChatStatusSuspended && cs.SuspendedBy == "" {
		return cs, nil
	}
	causedBy := cause.From(ctx)
	by := cs.SuspendedBy
	prev := cs.SuspendedPrev
	if prev == "" || prev == protocol.ChatStatusSuspended {
		prev = protocol.ChatStatusIdle
	}
	if wc := h.workerConnFor(cs.WorkerID); wc != nil && !h.sendWorkerJSON(wc, protocol.MsgAgentChatResume, protocol.AgentChatSuspend{ChatID: cs.ID}) {
		return cs, errChatControlUndelivered
	}
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: prev, Text: "Resumed by " + cause.DescribeActor(causedBy)}, hubchat.EmitOpts{
		Cause: &causedBy,
		Update: func(s *store.ChatSession) {
			s.SuspendedBy, s.SuspendedPrev = "", ""
		},
	})
	if by == store.SuspendedByUser {
		h.recordIntervention(ctx, causedBy, "resume", cs.WorkerID, "", cs.ID,
			fmt.Sprintf("%s resumed chat %s (%s)", textutil.Capitalize(cause.DescribeActor(causedBy)), cs.SID, cs.Title))
		h.recordAudit(ctx, store.AuditEvent{Action: AuditResume, WorkerID: cs.WorkerID, Message: "Resumed chat " + cs.SID,
			MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID})})
		h.releaseSessionHolds(ctx, "", cs.ID, "resumed by the user")
	}
	return h.store.GetChatSession(ctx, cs.ID)
}

// StopChatTurn interrupts a chat's running turn (user action).
func (h *Hub) StopChatTurn(ctx context.Context, chatID string) (store.ChatSession, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, err
	}
	if err := h.controlChat(ctx, chatControlRequest{SessionID: cs.ID, Cancel: true}); err != nil {
		return cs, err
	}
	return h.store.GetChatSession(ctx, cs.ID)
}

// StopChatWithGrace gracefully stops a chat session: cancels any in-flight turn, waits
// graceS on the daemon, then closes/kills the engine session.
func (h *Hub) StopChatWithGrace(ctx context.Context, chatID string, graceS int) (store.ChatSession, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, err
	}
	cs, err = h.stopChatWithGrace(ctx, cs, graceS, true)
	if err == nil {
		// Stopping the user's session on an issue ends it: the issue moves on.
		h.endDirectChatSession(ctx, cs, protocol.TaskStatusCompleted, "chat stopped")
	}
	return cs, err
}

func (h *Hub) stopChatWithGrace(ctx context.Context, cs store.ChatSession, graceS int, recordEvent bool) (store.ChatSession, error) {
	graceS = protocol.NormalizeStopGraceS(graceS)
	causedBy := cause.From(ctx)
	if cs.Backend != store.ChatBackendAgent {
		if err := h.controlChat(ctx, chatControlRequest{SessionID: cs.ID, Cancel: true}); err != nil {
			return cs, err
		}
	} else {
		wc := h.workerConnFor(cs.WorkerID)
		if wc != nil {
			h.sendWorkerJSON(wc, protocol.MsgAgentChatClose, protocol.AgentChatClose{
				ChatID:     cs.ID,
				CancelTurn: true,
				GraceS:     graceS,
			})
		}
		// A suspended chat, or a busy one whose machine is offline, is idle now; the
		// daemon reports a connected busy chat's end itself.
		if cs.Status == protocol.ChatStatusSuspended || (wc == nil && cs.Status.Busy()) {
			h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{
				Kind:   protocol.EventStatus,
				Status: protocol.ChatStatusIdle,
				Text:   "Stopped by " + cause.DescribeActor(causedBy),
			}, hubchat.EmitOpts{
				Cause: &causedBy,
				Update: func(s *store.ChatSession) {
					s.SuspendedBy, s.SuspendedPrev = "", ""
				},
			})
		}
	}
	if recordEvent {
		defer h.beginDeliveryBatch()()
		msg := fmt.Sprintf("%s stopped chat %s (%s) on %s (grace %ds)",
			textutil.Capitalize(cause.DescribeActor(causedBy)), cs.SID, cs.Title, h.workerLabel(ctx, cs.WorkerID), graceS)
		h.recordIntervention(ctx, causedBy, "stop_chat", cs.WorkerID, "", cs.ID, msg)
		h.recordAudit(ctx, store.AuditEvent{
			Action:   AuditStopChat,
			WorkerID: cs.WorkerID,
			Message:  msg,
			MetaJSON: audit.Meta(map[string]any{"chat_id": cs.ID, "grace_s": graceS}),
		})
	}
	return h.store.GetChatSession(ctx, cs.ID)
}

// VetoChat stops a chat's turn with a reason: remembered for the orchestrator, told to
// the chat itself on its next turn, and the chat is held.
func (h *Hub) VetoChat(ctx context.Context, chatID, reason, note string) (store.ChatSession, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return cs, err
	}
	label, err := vetoLabel(reason)
	if err != nil {
		return cs, err
	}
	if cs.Status == protocol.ChatStatusSuspended {
		if cs, err = h.resumeChat(ctx, cs); err != nil {
			return cs, err
		}
	}
	if cs.Status.Busy() {
		if err := h.controlChat(ctx, chatControlRequest{SessionID: cs.ID, Cancel: true}); err != nil {
			return cs, err
		}
	}
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	projID := store.DefaultProjectID
	what := fmt.Sprintf("chat %s (%s, %s on %s)", cs.SID, cs.Title, cs.Agent, h.workerLabel(ctx, cs.WorkerID))
	h.recordVeto(ctx, reason, label, note, what, cs.WorkerID, "", cs.ID, "project:"+projID)
	h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeSession, workerID: cs.WorkerID, chatID: cs.ID,
		summary: fmt.Sprintf("The user vetoed chat %s: %s", cs.SID, label)})
	return h.store.GetChatSession(ctx, cs.ID)
}

// --- machines ------------------------------------------------------------------------------

// ProjectStopResult is the response of project-scope stop interventions.
type ProjectStopResult struct {
	OK         bool   `json:"ok"`
	ProjectID  string `json:"project_id"`
	ProjectSID string `json:"project_sid"`
	Affected   int    `json:"affected"`
	GraceS     int    `json:"grace_s,omitzero"`
}

// DrainWorker sets or clears a machine's drain flag: drained machines finish their
// current work and receive nothing new.
func (h *Hub) DrainWorker(ctx context.Context, workerID string, drained bool) (fleetapi.WorkerControlResult, error) {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return fleetapi.WorkerControlResult{}, err
	}
	causedBy := cause.From(ctx)
	if err := h.store.SetWorkerDrained(ctx, w.ID, drained, time.Now().UTC()); err != nil {
		return fleetapi.WorkerControlResult{}, err
	}
	w, _ = h.store.GetWorker(ctx, w.ID)
	action, verb := "drain", "drained"
	if !drained {
		action, verb = "undrain", "undrained"
	}
	msg := fmt.Sprintf("%s %s %s", textutil.Capitalize(cause.DescribeActor(causedBy)), verb, w.Name)
	if drained {
		msg += ": it finishes its current work and accepts nothing new"
	}
	h.recordIntervention(ctx, causedBy, action, w.ID, "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{Action: AuditDrain, WorkerID: w.ID, Message: msg, MetaJSON: audit.Meta(map[string]any{"drained": drained})})
	h.broadcastWorker(ctx, w.ID)
	if !drained {
		h.kickScheduler()
	}
	return fleetapi.WorkerControlResult{OK: true, WorkerID: w.ID, Drained: drained}, nil
}

// broadcastWorker pushes a worker's current view to browsers.
func (h *Hub) broadcastWorker(ctx context.Context, workerID string) {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return
	}
	h.broadcastFleetUpdate(protocol.FleetKindWorker, toWorkerView(w, h.slotUse(ctx)[workerID], h.WorkerMetrics(workerID)))
}

// machineSessions lists a machine's live managed tasks and agent chats.
func (h *Hub) machineSessions(ctx context.Context, workerID string) ([]store.Task, []store.ChatSession) {
	if workerID == "" {
		return nil, nil
	}
	live, chats := h.liveSessions(ctx, workerID)
	tasks := live[:0]
	for _, t := range live {
		if t.Status != protocol.TaskStatusQueued {
			tasks = append(tasks, t)
		}
	}
	return tasks, chats
}

// liveTaskStatuses are the task statuses that are not terminal: queued, or holding a
// slot.
var liveTaskStatuses = append([]protocol.TaskStatus{protocol.TaskStatusQueued}, slotTaskStatuses...)

// liveTaskLimit bounds one status's read; live tasks never come near it.
const liveTaskLimit = 1 << 20

// liveSessions lists the managed tasks that are not terminal and the agent chats on
// workerID, or across the fleet when workerID is "". It reads by status and by
// machine, so no amount of finished work pushes a live session out of a page.
func (h *Hub) liveSessions(ctx context.Context, workerID string) ([]store.Task, []store.ChatSession) {
	var tasks []store.Task
	for _, status := range liveTaskStatuses {
		ts, err := h.store.ListTasks(ctx, status, workerID, liveTaskLimit)
		if err != nil {
			h.logger.Warn("list live tasks failed", "status", status, "worker_id", workerID, "err", err)
			continue
		}
		for _, t := range ts {
			if t.Origin != protocol.TaskOriginExternal {
				tasks = append(tasks, t)
			}
		}
	}
	workers := []string{workerID}
	if workerID == "" {
		ws, err := h.store.ListWorkers(ctx)
		if err != nil {
			h.logger.Warn("list workers for live chats failed", "err", err)
		}
		workers = workers[:0]
		for _, w := range ws {
			workers = append(workers, w.ID)
		}
	}
	var chats []store.ChatSession
	for _, id := range workers {
		cs, err := h.store.ListChatSessionsByWorker(ctx, id)
		if err != nil {
			h.logger.Warn("list live chats failed", "worker_id", id, "err", err)
			continue
		}
		chats = append(chats, cs...)
	}
	return tasks, chats
}

// SuspendAll suspends every running managed session on a machine and holds the machine.
func (h *Hub) SuspendAll(ctx context.Context, workerID string) (fleetapi.WorkerControlResult, error) {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return fleetapi.WorkerControlResult{}, err
	}
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	tasks, chats := h.machineSessions(ctx, w.ID)
	n := 0
	for _, t := range tasks {
		if suspendable(t) && t.Status != protocol.TaskStatusSuspended {
			if _, err := h.suspendTask(ctx, t, store.SuspendedByUser); err == nil {
				n++
			}
		}
	}
	for _, cs := range chats {
		if cs.Status.Busy() {
			if _, err := h.suspendChat(ctx, cs, store.SuspendedByUser); err == nil {
				n++
			}
		}
	}
	msg := fmt.Sprintf("%s suspended all %d running session(s) on %s", textutil.Capitalize(cause.DescribeActor(causedBy)), n, w.Name)
	h.recordIntervention(ctx, causedBy, "suspend_all", w.ID, "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{Action: AuditSuspendAll, WorkerID: w.ID, Message: msg})
	h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeMachine, workerID: w.ID,
		summary: fmt.Sprintf("The user suspended everything on %s", w.Name)})
	return fleetapi.WorkerControlResult{OK: true, WorkerID: w.ID, Drained: w.Drained, Affected: n}, nil
}

// ResumeAll resumes the sessions the user suspended on a machine and releases the
// machine's hold.
func (h *Hub) ResumeAll(ctx context.Context, workerID string) (fleetapi.WorkerControlResult, error) {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return fleetapi.WorkerControlResult{}, err
	}
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	tasks, chats := h.machineSessions(ctx, w.ID)
	n := 0
	for _, t := range tasks {
		if t.Status == protocol.TaskStatusSuspended && t.SuspendedBy == store.SuspendedByUser {
			if _, err := h.resumeTask(ctx, t); err == nil {
				n++
			}
		}
	}
	for _, cs := range chats {
		if cs.Status == protocol.ChatStatusSuspended && cs.SuspendedBy == store.SuspendedByUser {
			if _, err := h.resumeChat(ctx, cs); err == nil {
				n++
			}
		}
	}
	if holds, err := h.store.ListHolds(ctx, store.HoldFilter{ActiveOnly: true, WorkerID: w.ID}); err == nil {
		for _, hd := range holds {
			if hd.ScopeKind == store.HoldScopeMachine && hd.Resource == nil {
				_, _ = h.releaseHold(ctx, hd.ID, "resumed everything on the machine")
			}
		}
	}
	msg := fmt.Sprintf("%s resumed %d session(s) on %s", textutil.Capitalize(cause.DescribeActor(causedBy)), n, w.Name)
	h.recordIntervention(ctx, causedBy, "resume_all", w.ID, "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{Action: AuditResumeAll, WorkerID: w.ID, Message: msg})
	return fleetapi.WorkerControlResult{OK: true, WorkerID: w.ID, Drained: w.Drained, Affected: n}, nil
}

// StopAll cancels every managed task and stops every active agent chat on a machine
// with the default grace period, and holds the machine so nothing restarts automatically.
func (h *Hub) StopAll(ctx context.Context, workerID string) (fleetapi.WorkerControlResult, error) {
	return h.StopAllWithGrace(ctx, workerID, protocol.DefaultStopGraceS)
}

// StopAllWithGrace gracefully stops every managed task and active agent chat on a
// machine with graceS, holds the machine, records audit attribution, and delivers
// batched fleet events to orchestrators.
func (h *Hub) StopAllWithGrace(ctx context.Context, workerID string, graceS int) (fleetapi.WorkerControlResult, error) {
	graceS = protocol.NormalizeStopGraceS(graceS)
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return fleetapi.WorkerControlResult{}, err
	}
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	tasks, chats := h.machineSessions(ctx, w.ID)
	n := 0
	for _, t := range tasks {
		if _, err := h.cancelTaskWithGrace(ctx, t.ID, "stop all", graceS); err == nil {
			n++
		}
	}
	for _, cs := range chats {
		if cs.Backend == store.ChatBackendAgent && (cs.Status.Busy() || cs.Status == protocol.ChatStatusSuspended) {
			if _, err := h.stopChatWithGrace(ctx, cs, graceS, false); err == nil {
				n++
			}
		}
	}
	msg := fmt.Sprintf("%s stopped all %d session(s) on %s (grace %ds)", textutil.Capitalize(cause.DescribeActor(causedBy)), n, w.Name, graceS)
	h.recordIntervention(ctx, causedBy, "stop_all", w.ID, "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{
		Action:   AuditStopAll,
		WorkerID: w.ID,
		Message:  msg,
		MetaJSON: audit.Meta(map[string]any{"affected": n, "grace_s": graceS}),
	})
	h.holdAfterIntervention(ctx, causedBy, holdSpec{scope: store.HoldScopeMachine, workerID: w.ID,
		summary: fmt.Sprintf("The user stopped everything on %s", w.Name)})
	return fleetapi.WorkerControlResult{OK: true, WorkerID: w.ID, Drained: w.Drained, Affected: n, GraceS: graceS}, nil
}

// StopProject gracefully stops all active tasks and issue agent chats belonging to a
// project with graceS, attributed in audit and delivered to orchestrators as batched events.
func (h *Hub) StopProject(ctx context.Context, projectRef, reason string, graceS int) (ProjectStopResult, error) {
	graceS = protocol.NormalizeStopGraceS(graceS)
	proj, err := h.resolveProject(ctx, projectRef)
	if err != nil {
		return ProjectStopResult{}, err
	}
	causedBy := cause.From(ctx)
	defer h.beginDeliveryBatch()()
	n := 0
	tasks, chats := h.liveSessions(ctx, "")
	for _, t := range tasks {
		if t.ProjectID == proj.ID {
			if _, err := h.cancelTaskWithGrace(ctx, t.ID, "stop project", graceS); err == nil {
				n++
			}
		}
	}
	for _, cs := range chats {
		if cs.IssueID == "" || cs.QuestionID != "" || (!cs.Status.Busy() && cs.Status != protocol.ChatStatusSuspended) {
			continue
		}
		if tk, err := h.store.GetIssue(ctx, cs.IssueID); err != nil || tk.ProjectID != proj.ID {
			continue
		}
		if _, err := h.stopChatWithGrace(ctx, cs, graceS, false); err == nil {
			n++
		}
	}
	msg := fmt.Sprintf("%s stopped project %s (%s): %d active session(s) stopped (grace %ds)",
		textutil.Capitalize(cause.DescribeActor(causedBy)), proj.SID, proj.Name, n, graceS)
	if r := strings.TrimSpace(reason); r != "" {
		msg += " — " + r
	}
	h.recordIntervention(ctx, causedBy, "stop_project", "", "", "", msg)
	h.recordAudit(ctx, store.AuditEvent{
		Action:  AuditStopProject,
		Message: msg,
		MetaJSON: audit.Meta(map[string]any{
			"project_id":  proj.ID,
			"project_sid": proj.SID,
			"affected":    n,
			"grace_s":     graceS,
			"reason":      strings.TrimSpace(reason),
		}),
	})
	return ProjectStopResult{OK: true, ProjectID: proj.ID, ProjectSID: proj.SID, Affected: n, GraceS: graceS}, nil
}

// --- REST ------------------------------------------------------------------------------------

func writeControlError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
}

type vetoRequest struct {
	Reason string `json:"reason"`
	Note   string `json:"note"`
}

func (s *Server) handleSuspendTask(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.SuspendTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ResumeTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleVetoTask(w http.ResponseWriter, r *http.Request) {
	var body vetoRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := s.hub.VetoTask(r.Context(), r.PathValue("id"), body.Reason, body.Note)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func chatActionResult(cs store.ChatSession) map[string]any {
	return map[string]any{"ok": true, "chat_id": cs.ID, "status": cs.Status}
}

func (s *Server) handleSuspendChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.hub.SuspendChat(r.Context(), r.PathValue("id"))
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, chatActionResult(cs))
}

func (s *Server) handleResumeChat(w http.ResponseWriter, r *http.Request) {
	cs, err := s.hub.ResumeChat(r.Context(), r.PathValue("id"))
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, chatActionResult(cs))
}

type stopRequest struct {
	GraceS int    `json:"grace_s"`
	Reason string `json:"reason"`
}

func (s *Server) handleStopChat(w http.ResponseWriter, r *http.Request) {
	var body stopRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	var (
		cs  store.ChatSession
		err error
	)
	if body.GraceS > 0 {
		cs, err = s.hub.StopChatWithGrace(r.Context(), r.PathValue("id"), body.GraceS)
	} else {
		cs, err = s.hub.StopChatTurn(r.Context(), r.PathValue("id"))
	}
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, chatActionResult(cs))
}

func (s *Server) handleVetoChat(w http.ResponseWriter, r *http.Request) {
	var body vetoRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	cs, err := s.hub.VetoChat(r.Context(), r.PathValue("id"), body.Reason, body.Note)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, chatActionResult(cs))
}

func (s *Server) handleDrainWorker(w http.ResponseWriter, r *http.Request) {
	body := struct {
		Drained *bool `json:"drained"`
	}{}
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	drained := true
	if body.Drained != nil {
		drained = *body.Drained
	}
	res, err := s.hub.DrainWorker(r.Context(), r.PathValue("id"), drained)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) workerControl(fn func(*Hub, context.Context, string) (fleetapi.WorkerControlResult, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, err := fn(s.hub, r.Context(), r.PathValue("id"))
		if err != nil {
			writeControlError(w, err)
			return
		}
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

func (s *Server) handleStopAllWorker(w http.ResponseWriter, r *http.Request) {
	var body stopRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := s.hub.StopAllWithGrace(r.Context(), r.PathValue("id"), body.GraceS)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopProject(w http.ResponseWriter, r *http.Request) {
	var body stopRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := s.hub.StopProject(r.Context(), r.PathValue("id"), body.Reason, body.GraceS)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetFleetPause(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, fleetapi.FleetPauseState{FleetPause: s.hub.fleetPause(r.Context())})
}

func (s *Server) handlePauseFleet(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.PauseEverything(r.Context())
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopFleet(w http.ResponseWriter, r *http.Request) {
	var body stopRequest
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := s.hub.StopEverything(r.Context(), body.GraceS)
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleResumeFleet(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ResumeEverything(r.Context())
	if err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

// registerInterventionRoutes registers the human control routes (PRD §5.8a): interventions, holds, open requests, overrides, vetoes and the fleet timeline.
func (s *Server) registerInterventionRoutes() {
	s.mux.Handle("GET /api/policy/report", s.requireBrowserAuth(s.handlePolicyReport))
	s.mux.Handle("POST /api/workers/{id}/processes/kill", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleKillProcess)))
	// Human control (PRD §5.8a): interventions, holds, open requests, the fleet timeline.
	s.mux.Handle("POST /api/tasks/{id}/suspend", s.requireBrowserAuth(s.byRef(ids.Task, s.handleSuspendTask)))
	s.mux.Handle("POST /api/tasks/{id}/resume", s.requireBrowserAuth(s.byRef(ids.Task, s.handleResumeTask)))
	s.mux.Handle("POST /api/tasks/{id}/veto", s.requireBrowserAuth(s.byRef(ids.Task, s.handleVetoTask)))
	s.mux.Handle("POST /api/chats/{id}/suspend", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSuspendChat)))
	s.mux.Handle("POST /api/chats/{id}/resume", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleResumeChat)))
	s.mux.Handle("POST /api/chats/{id}/stop", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleStopChat)))
	s.mux.Handle("POST /api/chats/{id}/veto", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleVetoChat)))
	s.mux.Handle("POST /api/workers/{id}/drain", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleDrainWorker)))
	s.mux.Handle("POST /api/workers/{id}/suspend-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.workerControl((*Hub).SuspendAll))))
	s.mux.Handle("POST /api/workers/{id}/resume-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.workerControl((*Hub).ResumeAll))))
	s.mux.Handle("POST /api/workers/{id}/stop-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleStopAllWorker)))
	s.mux.Handle("POST /api/projects/{id}/stop", s.requireBrowserAuth(s.byRef(ids.Project, s.handleStopProject)))
	s.mux.Handle("GET /api/fleet/pause", s.requireBrowserAuth(s.handleGetFleetPause))
	s.mux.Handle("POST /api/fleet/pause", s.requireBrowserAuth(s.handlePauseFleet))
	s.mux.Handle("POST /api/fleet/stop", s.requireBrowserAuth(s.handleStopFleet))
	s.mux.Handle("POST /api/fleet/resume", s.requireBrowserAuth(s.handleResumeFleet))
	s.mux.Handle("GET /api/holds", s.requireBrowserAuth(s.handleListHolds))
	s.mux.Handle("POST /api/holds", s.requireBrowserAuth(s.handleCreateHold))
	s.mux.Handle("POST /api/holds/{id}/release", s.requireBrowserAuth(s.byRef(ids.Hold, s.handleReleaseHold)))
	s.mux.Handle("GET /api/requests", s.requireBrowserAuth(s.handleListRequests))
	s.mux.Handle("POST /api/requests/{id}/resolve", s.requireBrowserAuth(s.byRef(ids.Request, s.handleResolveRequest)))
	s.mux.Handle("GET /api/overrides", s.requireBrowserAuth(s.handleListOverrides))
	s.mux.Handle("POST /api/overrides", s.requireBrowserAuth(s.handleCreateOverride))
	s.mux.Handle("POST /api/overrides/{id}/approve", s.requireBrowserAuth(s.byRef(ids.Override, s.decideOverrideHandler(true))))
	s.mux.Handle("POST /api/overrides/{id}/deny", s.requireBrowserAuth(s.byRef(ids.Override, s.decideOverrideHandler(false))))
	s.mux.Handle("GET /api/vetoes", s.requireBrowserAuth(s.handleListVetoes))
	s.mux.Handle("POST /api/vetoes/{id}/dismiss", s.requireBrowserAuth(s.byRef(ids.Veto, s.handleDismissVeto)))
	s.mux.Handle("GET /api/events", s.requireBrowserAuth(s.handleListFleetEvents))
}
