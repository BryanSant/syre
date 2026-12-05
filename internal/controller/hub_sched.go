package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// DispatchToWorker sends task.start to workerID and tracks the assignment.
func (h *Hub) DispatchToWorker(workerID string, payload protocol.TaskStartPayload) error {
	h.mu.Lock()
	wc, ok := h.workers[workerID]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("worker %s is not connected", workerID)
	}
	h.taskWorker[payload.TaskID] = workerID
	h.mu.Unlock()

	wc.mu.Lock()
	wc.activeTasks[payload.TaskID] = true
	wc.mu.Unlock()

	if payload.Agent != "shell" && payload.SessionKind != "terminal" && len(payload.MCPServers) == 0 {
		if srv, ok := h.ensureTaskMCPServer(workerID, payload.TaskID); ok {
			payload.MCPServers = []protocol.AgentMCPServer{srv}
		}
	}

	if payload.CredentialLease == nil && payload.Agent != "shell" && payload.SessionKind != "terminal" {
		lease, lErr := h.AcquireVaultLease(h.ctx, payload.Agent, payload.AccountID, "task:"+payload.TaskID)
		if lErr != nil {
			wc.mu.Lock()
			delete(wc.activeTasks, payload.TaskID)
			wc.mu.Unlock()
			h.mu.Lock()
			if h.taskWorker[payload.TaskID] == workerID {
				delete(h.taskWorker, payload.TaskID)
			}
			h.mu.Unlock()
			return fmt.Errorf("credential vault lease for %s: %w", payload.Agent, lErr)
		}
		if lease != nil {
			payload.CredentialLease = lease
			payload.AccountID = lease.ProfileID
		}
	}
	if payload.AgentSetup == nil && payload.Agent != "shell" && payload.SessionKind != "terminal" {
		var ticketID, projectID string
		if t, err := h.store.GetTask(h.ctx, payload.TaskID); err == nil {
			projectID = t.ProjectID
		}
		if payload.TicketSID != "" {
			if tk, err := h.store.GetTicketByRef(h.ctx, payload.TicketSID); err == nil {
				ticketID = tk.ID
				if projectID == "" {
					projectID = tk.ProjectID
				}
			}
		}
		if setup, err := h.ResolveAgentSetup(h.ctx, ticketID, projectID, workerID, nil); err == nil && setup != nil {
			payload.AgentSetup = setup
		}
	}

	if !h.sendWorkerJSON(wc, protocol.MsgTaskStart, payload) {
		h.ReleaseVaultLease(h.ctx, "task:"+payload.TaskID)
		wc.mu.Lock()
		delete(wc.activeTasks, payload.TaskID)
		wc.mu.Unlock()
		h.mu.Lock()
		if h.taskWorker[payload.TaskID] == workerID {
			delete(h.taskWorker, payload.TaskID)
		}
		h.mu.Unlock()
		return fmt.Errorf("failed to enqueue task.start to worker %s", workerID)
	}
	return nil
}

// kickScheduler requests a SchedulePending run on a tracked background goroutine.
// Concurrent kicks coalesce: at most one run is active and at most one more is
// queued behind it, so a burst of hellos or terminal statuses costs one or two passes.
func (h *Hub) kickScheduler() {
	h.schedDirty.Store(true)
	if !h.schedRunning.CompareAndSwap(false, true) {
		return
	}
	started := h.goBackground(func(ctx context.Context) {
		for {
			for h.schedDirty.Swap(false) {
				if ctx.Err() != nil {
					break
				}
				h.SchedulePending(ctx)
			}
			h.schedRunning.Store(false)
			// A kick may have landed between the last Swap and the Store above.
			if ctx.Err() != nil || !h.schedDirty.Load() || !h.schedRunning.CompareAndSwap(false, true) {
				return
			}
		}
	})
	if !started {
		h.schedRunning.Store(false)
	}
}

// taskStartSpec returns the persisted task.start payload and worker selector for t,
// and whether its worker was explicitly pinned. DispatchTask stores the spec with the
// task, so a task without a valid one is an error.
func (h *Hub) taskStartSpec(ctx context.Context, t store.Task) (protocol.TaskStartPayload, WorkerSelector, bool, error) {
	var (
		payload protocol.TaskStartPayload
		sel     WorkerSelector
	)
	spec, err := h.store.GetTaskStartSpec(ctx, t.ID)
	if err != nil {
		return payload, sel, false, err
	}
	if spec.PayloadJSON == "" || spec.SelectorJSON == "" {
		return payload, sel, false, errors.New("task has no start spec")
	}
	if err := json.Unmarshal([]byte(spec.PayloadJSON), &payload); err != nil {
		return payload, sel, false, fmt.Errorf("decode start payload: %w", err)
	}
	if err := json.Unmarshal([]byte(spec.SelectorJSON), &sel); err != nil {
		return payload, sel, false, fmt.Errorf("decode worker selector: %w", err)
	}
	payload.TaskID = t.ID
	payload.SID = t.SID
	return payload, sel, spec.WorkerPinned, nil
}

// schedulableWorkers snapshots currently connected, non-drained workers along with
// their active task counts, approved slot overrides, and active machine directives.
func (h *Hub) schedulableWorkers(ctx context.Context) ([]store.Worker, map[string]int, slotPlan, bool) {
	all, err := h.store.ListWorkers(ctx)
	if err != nil {
		return nil, nil, slotPlan{}, false
	}
	// Only connected workers can receive task.start; a disconnected-but-online
	// worker would otherwise win placement and leave the task waiting. Drained machines
	// accept nothing new.
	workers := make([]store.Worker, 0, len(all))
	for _, w := range all {
		if h.acceptsNewWork(w.ID) && !w.Drained {
			workers = append(workers, w)
		}
	}
	if len(workers) == 0 {
		return nil, nil, slotPlan{}, false
	}
	counts := h.ActiveTaskCounts()
	// Approved machine_slots overrides raise a machine's slot limit while they last.
	// Directives then tighten: pause and drain drop the machine, throttle caps it.
	workers, slots := h.applySlotOverrides(ctx, workers)
	before := make(map[string]int, len(workers))
	for _, w := range workers {
		before[w.ID] = w.MaxConcurrent
	}
	workers = h.applyMachineDirectives(ctx, workers)
	for _, w := range workers {
		if w.MaxConcurrent < before[w.ID] {
			if slots.throttle == nil {
				slots.throttle = map[string]int{}
			}
			slots.throttle[w.ID] = w.MaxConcurrent
		}
	}
	return workers, counts, slots, len(workers) > 0
}

// SchedulePending dispatches queued tasks to connected workers with capacity.
// Runs are serialized, and each task is claimed atomically in the store
// (queued -> assigned) before task.start is sent, so a task is never dispatched
// twice. A failed send returns the task to queued.
func (h *Hub) SchedulePending(ctx context.Context) {
	h.schedMu.Lock()
	defer h.schedMu.Unlock()

	// Pause everything stops all dispatching until the user resumes.
	if h.fleetPaused(ctx) {
		return
	}
	tasks, err := h.store.ListTasks(ctx, protocol.TaskStatusQueued, "", 200)
	if err != nil {
		return
	}
	// Admission refusals of work this pass leaves queued: the scheduler runs again when
	// one of those gates opens (a pace window or cooldown ending, or a heartbeat).
	var waits []admissionWait
	defer func() { h.admission.setWaiting(waits, h.kickScheduler) }()
	if len(tasks) > 0 {
		if workers, counts, slots, ok := h.schedulableWorkers(ctx); ok {
			scopes := map[string]machineScope{}
			caps := h.loadProjectCaps(ctx)
			for _, t := range dispatchOrder(tasks, h.expeditedTasks(ctx)) {
				// A pause stored while this pass was already inside the function wins
				// before the claim. The check at the top is not enough: listing directives
				// and choosing a machine takes long enough for Pause everything to land.
				if ctx.Err() != nil || h.fleetPaused(ctx) {
					return
				}
				waitsBefore := len(waits)
				if t.Origin == protocol.TaskOriginExternal {
					continue
				}
				// The project is at its concurrency cap: the task waits its turn (SYR-WZGZ6).
				if _, full := caps.full(t.ProjectID); full {
					continue
				}
				payload, sel, pinned, err := h.taskStartSpec(ctx, t)
				if err != nil {
					h.logger.Error("queued task has no usable start spec; skipping it", "task_id", t.ID, "err", err)
					continue
				}
				// Held machines (and machines holding a resource the task's prompt names) get no
				// automatic placement; the task waits until the user releases the hold.
				eligible := make([]store.Worker, 0, len(workers))
				lifted := map[string]*store.Override{}
				// Checked as who dispatched it: a task the user queued is the user's work.
				pctx := ctx
				if t.Cause != nil {
					pctx = withCause(ctx, *t.Cause)
				}
				admitted, lifts := h.applyMachinePolicy(pctx, workers, counts, taskWork(t.TicketID), taskSubject(t.ID))
				for _, w := range admitted {
					if _, held, ov := h.holdVerdict(ctx, holdCheck{workerID: w.ID, taskID: t.ID, chatID: t.ParentChatID, text: t.Prompt}); !held {
						eligible = append(eligible, w)
						lifted[w.ID] = ov
					}
				}
				// Work an Orchestrator chat queued stays inside the chat's machines (SYR-FJA2T).
				// Work for a ticket stays inside its Run on (SYR-0M4QQ).
				var scopeRejected []Rejection
				if t.ParentChatID != "" {
					sc, seen := scopes["chat:"+t.ParentChatID]
					if !seen {
						sc = h.orchestratorScope(ctx, t.ParentChatID)
						scopes["chat:"+t.ParentChatID] = sc
					}
					eligible, scopeRejected = filterScope(eligible, sc)
				}
				if t.TicketID != "" {
					sc, seen := scopes["ticket:"+t.TicketID]
					if !seen {
						sc = h.ticketScope(ctx, t.TicketID)
						scopes["ticket:"+t.TicketID] = sc
					}
					var dropped []Rejection
					eligible, dropped = filterScope(eligible, sc)
					scopeRejected = append(scopeRejected, dropped...)
				}
				subNote := ""
				if payload.Agent != "shell" && payload.SessionKind != "terminal" {
					dec, idx := h.applyProviderPlacement(ctx, payload.Agent, payload.AccountID, false, eligible)
					payload.Agent = dec.Agent
					payload.AccountID = dec.AccountID
					subNote = dec.Substitution
					eligible = filterProviderWorkers(eligible, payload.Agent, idx)
				}
				peak := h.expectedPeak(ctx, t.WorkKey, "")
				workPeak := peak
				if workPeak == 0 && payload.Agent != "shell" && payload.SessionKind != "terminal" {
					workPeak = capacity.UnknownTaskPeakMB
				}
				scope := h.placementScopeOf(ctx, t.ProjectID, t.RepoID, t.Workdir, t.Branch, t.WorkKey)
				popts := h.placementOpts(ctx, scope, peak, t.ID, nil)
				popts.Work.PeakMB = workPeak
				popts.Admission = func(w store.Worker) WorkerAdmission {
					adm := h.workerAdmission(ctx, w, counts[w.ID], int(workPeak))
					limit, throttled := slots.throttle[w.ID]
					if throttled {
						adm = adm.throttled(limit, counts[w.ID])
					}
					if adm.State != AdmissionAccepting {
						waits = append(waits, admissionWaitOf(w.ID, adm, int(workPeak), limit))
					}
					return adm
				}
				var affPlan epicAffinityPlan
				var dispatchUnit string
				if t.TicketID != "" {
					var affFn func(store.Worker) float64
					affPlan, affFn = h.epicAffinityForTicket(ctx, t.ProjectID, t.TicketID)
					popts.EpicAffinity = affFn
					dispatchUnit = h.effectiveDispatchUnit(ctx, t.ProjectID)
				}
				if payload.SessionKind != "terminal" {
					popts = h.withAccounts(ctx, popts, payload.Agent, payload.AccountID, t.Cause == nil || isAutomatic(*t.Cause))
				}
				w, pout, ok := SelectWorkerScored(eligible, counts, sel, payload.Agent, t.PermissionMode, popts)
				pout.Rejected = append(scopeRejected, pout.Rejected...)
				if ok && payload.AccountID == "" {
					payload.AccountID = chosenAccount(pout, w.ID)
				}
				if !ok {
					continue
				}
				if payload.Agent == "" && t.Agent != "shell" && payload.SessionKind != "terminal" {
					idx, _ := h.loadProviderIndex(ctx)
					payload.Agent = pickAllowedAgent(w, idx)
					if payload.Agent == "" {
						continue
					}
				}
				if h.checkAccountLoggedIn(ctx, w.ID, payload.Agent, payload.AccountID) != nil {
					// Leave it queued: the account must sign in again first.
					continue
				}
				if h.fleetPaused(ctx) {
					return
				}
				// The same work runs the same way whether DispatchTask placed it at once or
				// it waited here: as an agent chat where runsAsChat says so.
				asChat := h.runsAsChat(w.ID, t.Origin, t.Mode, payload.SessionKind, payload.Agent, payload.Prompt)
				var claimed bool
				if asChat {
					claimed, err = h.store.ClaimQueuedTaskAsChat(ctx, t.ID, w.ID, time.Now().UTC(), causeScheduler)
				} else {
					claimed, err = h.store.ClaimQueuedTask(ctx, t.ID, w.ID, causeScheduler)
				}
				if err != nil || !claimed {
					continue
				}
				caps.started(t.ProjectID)
				pinfo := placementWorkInfo{peak: peak, dispatchUnit: dispatchUnit}
				if t.TicketID != "" {
					pinfo.epicAffinity = affPlan.explain(w, true)
				}
				h.logPlacement(ctx, taskSubject(t.ID), t.WorkKey, "scheduler", w.ID, pout, pinfo)
				if payload.Shell == "" && (payload.Agent == "shell" || payload.SessionKind == "terminal") && w.DefaultShell != "" {
					payload.Shell = w.DefaultShell
				}
				if payload.Agent != "shell" && payload.SessionKind != "terminal" {
					payload.UseGitBash = w.AgentsUseGitBash
					payload.Bindings = h.taskRepoBindings(ctx, t, w.ID)
				}
				if h.fleetPaused(ctx) {
					_, _ = h.store.RequeueTask(ctx, t.ID, "", pinned, causeScheduler)
					return
				}
				if asChat {
					claimedTask, err := h.store.GetTask(ctx, t.ID)
					if err != nil {
						_, _ = h.store.UpdateTaskStatus(ctx, t.ID, protocol.TaskStatusFailed, "chat dispatch failed: "+err.Error(), "", nil, causeScheduler)
					} else {
						_, err = h.startTaskChat(ctx, claimedTask, payload, w.ID, causeScheduler) // fails the task on error
					}
					if err != nil {
						h.logger.Warn("starting a queued task as an agent chat failed", "task_id", t.ID, "worker_id", w.ID, "err", err)
						continue
					}
				} else if err := h.DispatchToWorker(w.ID, payload); err != nil {
					h.logger.Warn("dispatch of queued task failed; returning it to the queue",
						"task_id", t.ID, "worker_id", w.ID, "err", err)
					_, _ = h.store.RequeueTask(ctx, t.ID, "", pinned, causeScheduler)
					continue
				}
				h.admission.recordLaunch(w.ID, workPeak, time.Now())
				waits = waits[:waitsBefore] // placed: nothing of this task waits
				if subNote != "" {
					h.recordAttemptSubstitution(ctx, t.ID, t.TicketID, w.ID, payload.Agent, payload.AccountID, subNote, 0)
				}
				if ov := lifted[w.ID]; ov != nil {
					h.useOverride(ctx, *ov)
				}
				h.placed(ctx, slots, w.ID, counts[w.ID])
				h.liftUsed(ctx, lifts, w.ID)
				counts[w.ID]++
				if updated, err := h.store.GetTask(ctx, t.ID); err == nil {
					h.recordTaskTransition(ctx, updated, protocol.TaskStatusQueued, causeScheduler, "placed on "+w.Name)
					h.broadcastFleetUpdate("task", updated)
				}
			}
		}
	}

	// Ready queue: after queued tasks, claim and dispatch ready tickets for projects with autopilot enabled.
	h.scheduleDispatchableTickets(ctx)
}

// dispatchOrder is the order queued tasks are placed in: expedited tasks first, then the
// rest, each oldest first. tasks is newest first (ListTasks).
func dispatchOrder(tasks []store.Task, expedited map[string]bool) []store.Task {
	out := make([]store.Task, 0, len(tasks))
	for _, first := range []bool{true, false} {
		for i := len(tasks) - 1; i >= 0; i-- {
			if expedited[tasks[i].ID] == first {
				out = append(out, tasks[i])
			}
		}
	}
	return out
}

// SendSteer forwards task.steer to the worker running taskID.
func (h *Hub) SendSteer(taskID, inputText string, appendNewline bool) error {
	h.mu.RLock()
	wc := h.workerForTaskLocked(taskID)
	h.mu.RUnlock()
	if wc == nil {
		return fmt.Errorf("no connected worker for task %s", taskID)
	}
	if !h.sendWorkerJSON(wc, protocol.MsgTaskSteer, protocol.TaskSteerPayload{
		TaskID:        taskID,
		InputText:     inputText,
		AppendNewline: appendNewline,
	}) {
		return fmt.Errorf("worker send queue full")
	}
	return nil
}

// SendCancel forwards task.cancel to the worker running taskID with the default grace period.
func (h *Hub) SendCancel(taskID string) bool {
	return h.SendCancelWithGrace(taskID, protocol.DefaultStopGraceS)
}

// SendCancelWithGrace forwards task.cancel with a normalized grace_s to the worker running taskID.
func (h *Hub) SendCancelWithGrace(taskID string, graceS int) bool {
	h.mu.RLock()
	wc := h.workerForTaskLocked(taskID)
	h.mu.RUnlock()
	if wc == nil {
		return false
	}
	return h.sendWorkerJSON(wc, protocol.MsgTaskCancel, protocol.TaskCancelPayload{
		TaskID: taskID,
		GraceS: protocol.NormalizeStopGraceS(graceS),
	})
}

// WaitForTask returns a channel that receives the task when it reaches a terminal status.
func (h *Hub) WaitForTask(taskID string) (<-chan store.Task, func()) {
	ch := make(chan store.Task, 1)
	h.mu.Lock()
	h.waiters[taskID] = append(h.waiters[taskID], ch)
	h.mu.Unlock()

	cancel := func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		list := h.waiters[taskID]
		for i, item := range list {
			if item == ch {
				h.waiters[taskID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(h.waiters[taskID]) == 0 {
			delete(h.waiters, taskID)
		}
	}
	return ch, cancel
}

// notifyTaskDone wakes waiters for a task that reached a terminal status and
// drops the hub's task->worker routing entry for it.
func (h *Hub) notifyTaskDone(t store.Task) {
	h.mu.Lock()
	list := h.waiters[t.ID]
	delete(h.waiters, t.ID)
	delete(h.taskWorker, t.ID)
	h.mu.Unlock()

	for _, ch := range list {
		select {
		case ch <- t:
		default:
		}
	}
}

// forgetTask drops the task->worker routing entry (task finished, requeued or orphaned).
func (h *Hub) forgetTask(taskID string) {
	h.mu.Lock()
	delete(h.taskWorker, taskID)
	h.mu.Unlock()
}

func (h *Hub) workerForTaskLocked(taskID string) *workerConn {
	wid, ok := h.taskWorker[taskID]
	if !ok {
		return nil
	}
	return h.workers[wid]
}
