package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
)

// placementPart is the Hub state of placement: the scheduler's single flight, admission
// pacing, machine load and its history, and why work waits.
type placementPart struct {
	// Scheduler single-flight: schedMu serializes SchedulePending runs and
	// schedRunning/schedDirty coalesce kicks into at most one queued rerun.
	schedMu      sync.Mutex
	schedRunning atomic.Bool
	schedDirty   atomic.Bool
	// estimates caches running sessions' work keys and expected peaks (capacity.go).
	estimates estimateCache
	// load is every worker's smoothed load score (load.go).
	load      loadState
	admission admissionTracker
	// waiting remembers why the scheduler last left each task or issue waiting
	// (placement_gate.go: noteWaiting).
	waiting waitLog
	metrics metricHistory
}

// start runs the machine history loop: periodic flush, hourly roll-up and retention
// (load_history.go).
func (*placementPart) start(h *Hub) { h.goBackground(h.vitalsLoop) }

// stop flushes the in-progress history buckets, so they are kept across a restart.
func (*placementPart) stop(ctx context.Context, h *Hub) {
	h.flushVitals(ctx, true)
	h.flushMetrics(ctx, true)
}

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
		lease, lErr := h.subscriptions.AcquireLease(h.ctx, payload.Agent, payload.AccountID, "task:"+payload.TaskID)
		if lErr != nil {
			wc.mu.Lock()
			delete(wc.activeTasks, payload.TaskID)
			wc.mu.Unlock()
			h.mu.Lock()
			if h.taskWorker[payload.TaskID] == workerID {
				delete(h.taskWorker, payload.TaskID)
			}
			h.mu.Unlock()
			return fmt.Errorf("subscription lease for %s: %w", payload.Agent, lErr)
		}
		payload.CredentialLease = lease
		payload.AccountID = lease.SubscriptionID
	}
	if payload.AgentSetup == nil && payload.Agent != "shell" && payload.SessionKind != "terminal" {
		var issueID, projectID string
		if t, err := h.store.GetTask(h.ctx, payload.TaskID); err == nil {
			projectID = t.ProjectID
		}
		if payload.IssueSID != "" {
			if tk, err := h.store.GetIssueByRef(h.ctx, payload.IssueSID); err == nil {
				issueID = tk.ID
				if projectID == "" {
					projectID = tk.ProjectID
				}
			}
		}
		if setup, err := h.subscriptions.ResolveAgentSetup(h.ctx, issueID, projectID, workerID, nil); err == nil && setup != nil {
			payload.AgentSetup = setup
		}
	}

	if !h.sendWorkerJSON(wc, protocol.MsgTaskStart, payload) {
		h.subscriptions.ReleaseLease(h.ctx, "task:"+payload.TaskID)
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
func (h *Hub) taskStartSpec(ctx context.Context, t store.Task) (protocol.TaskStartPayload, fleetapi.WorkerSelector, bool, error) {
	var (
		payload protocol.TaskStartPayload
		sel     fleetapi.WorkerSelector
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

// SchedulePending dispatches queued tasks to connected workers with capacity, then
// ready issues. Runs are serialized (with DispatchTask's placements too), and each task
// is claimed atomically in the store (queued -> assigned) before task.start is sent, so
// a task is never dispatched twice. A failed send returns the task to queued.
func (h *Hub) SchedulePending(ctx context.Context) {
	h.schedMu.Lock()
	defer h.schedMu.Unlock()

	// Pause everything stops all dispatching until the user resumes. The scheduler starts
	// nothing while it lasts, a task a person queued included: Pause everything is the
	// emergency stop, and only a person starting work by hand (DispatchTask) gets past it.
	if h.fleetPaused(ctx) {
		return
	}
	// Gate refusals of work this pass leaves waiting: the scheduler runs again when one
	// of those gates opens (a pace window or cooldown ending, or a heartbeat).
	var waits []placementWait
	h.waiting.beginPass()
	defer func() {
		h.waiting.endPass()
		h.admission.setWaiting(waits, h.kickScheduler)
	}()
	if !h.scheduleQueuedTasks(ctx, &waits) {
		return
	}
	// The factory domains' queued work (pipeline runs at merged commits): automatic work,
	// placed before new issue runs so the build of what merged is not starved by more
	// work (fleet_dispatch.go).
	h.dispatch.schedule(ctx, &waits)
	// Ready queue: after queued tasks, claim and dispatch ready issues for projects with autopilot enabled.
	h.scheduleDispatchableIssues(ctx, &waits)
}

// scheduleQueuedTasks places the queued tasks it can; false when a fleet pause landed
// during the pass.
func (h *Hub) scheduleQueuedTasks(ctx context.Context, waits *[]placementWait) bool {
	tasks, err := h.store.ListOldestQueuedTasks(ctx, 200)
	if err != nil || len(tasks) == 0 {
		return true
	}
	fleet, err := h.placementFleet(ctx)
	if err != nil || len(fleet.workers) == 0 {
		return true
	}
	p := &queuedPass{
		h: h, waits: waits, fleet: fleet,
		scopes: map[string]machineScope{},
		caps:   h.loadProjectCaps(ctx),
		// What every task of the pass decides with, read once: provider directives, the
		// fleet's dispatch unit, and each project's issues and settings.
		providers:  h.loadProviderPass(ctx),
		fleetUnit:  h.fleetDispatchUnit(ctx),
		projects:   map[string]*store.Project{},
		projIssues: map[string][]store.Issue{},
	}
	for _, t := range dispatchOrder(tasks, h.expeditedTasks(ctx)) {
		// A pause stored while this pass runs wins before the claim (checked there).
		if ctx.Err() != nil {
			return false
		}
		if !p.scheduleOne(ctx, t) {
			return false
		}
	}
	return true
}

// queuedPass is what one scheduler pass over the queued tasks reads once and shares
// between tasks: the fleet, the scopes and projects already loaded, the project caps,
// the provider directives and the fleet's dispatch unit.
type queuedPass struct {
	h          *Hub
	waits      *[]placementWait
	fleet      placementFleet
	scopes     map[string]machineScope
	caps       *projectCaps
	providers  providerPass
	fleetUnit  string
	projects   map[string]*store.Project
	projIssues map[string][]store.Issue
}

// queuedTask is one queued task as the pass places it: its start spec, the machines it
// may go to, the provider substitution, and once placed, the machine and the gate.
type queuedTask struct {
	t             store.Task
	payload       protocol.TaskStartPayload
	sel           fleetapi.WorkerSelector
	pinned        bool
	automatic     bool
	eligible      []store.Worker
	scopeRejected []fleetapi.Rejection
	subNote       string
	gate          *gateRun
	affPlan       epicAffinityPlan
	pinfo         placementWorkInfo
	w             store.Worker
	pout          fleetapi.PlacementOutcome
	asChat        bool
}

// projectOf is the project id's row, read once per pass; nil when it cannot be read.
func (p *queuedPass) projectOf(ctx context.Context, id string) *store.Project {
	pr, seen := p.projects[id]
	if !seen {
		if got, err := p.h.store.GetProject(ctx, id); err == nil {
			pr = &got
		}
		p.projects[id] = pr
	}
	return pr
}

// scheduleOne places, claims and starts one queued task when it can; false when a fleet
// pause landed and the pass must stop.
func (p *queuedPass) scheduleOne(ctx context.Context, t store.Task) bool {
	q, ok := p.prepare(ctx, t)
	if !ok {
		return true
	}
	if !p.place(ctx, q) || !p.settleAgent(ctx, q) {
		return true
	}
	if p.h.fleetPaused(ctx) {
		return false
	}
	if !p.claim(ctx, q) {
		return true
	}
	return p.start(ctx, q)
}

// prepare reads the task's start spec and narrows the fleet to the machines it may go
// to (its chat's and issue's scopes, the provider decision); false when the task is
// skipped this pass.
func (p *queuedPass) prepare(ctx context.Context, t store.Task) (*queuedTask, bool) {
	h := p.h
	if t.Origin == protocol.TaskOriginExternal {
		return nil, false
	}
	// Checked as who dispatched it: a task the user queued is the user's work.
	automatic := t.Cause == nil || cause.IsAutomatic(*t.Cause)
	// The project is at its concurrency cap: automatic work waits its turn; a person's
	// is not held back (SYR-WZGZ6, as DispatchTask).
	if _, full := p.caps.full(t.ProjectID); full && automatic {
		return nil, false
	}
	payload, sel, pinned, err := h.taskStartSpec(ctx, t)
	if err != nil {
		h.logger.Error("queued task has no usable start spec; skipping it", "task_id", t.ID, "err", err)
		return nil, false
	}
	q := &queuedTask{t: t, payload: payload, sel: sel, pinned: pinned, automatic: automatic}
	q.eligible, q.scopeRejected = p.scoped(ctx, t)
	if q.payload.Agent != "shell" && q.payload.SessionKind != "terminal" {
		dec := p.providers.decide(q.payload.Agent, q.payload.AccountID, false, q.eligible)
		q.payload.Agent = dec.Agent
		q.payload.AccountID = dec.AccountID
		q.subNote = dec.Substitution
		q.eligible = filterProviderWorkers(q.eligible, q.payload.Agent, p.providers.idx)
	}
	return q, true
}

// scoped is the fleet narrowed to the task's scopes, with the machines each scope
// dropped: work an Orchestrator chat queued stays inside the chat's machines
// (SYR-FJA2T), work for an issue inside its Run on (SYR-0M4QQ).
func (p *queuedPass) scoped(ctx context.Context, t store.Task) ([]store.Worker, []fleetapi.Rejection) {
	h := p.h
	eligible := p.fleet.workers
	var scopeRejected []fleetapi.Rejection
	if t.ParentChatID != "" {
		sc, seen := p.scopes["chat:"+t.ParentChatID]
		if !seen {
			sc = h.orchestratorScope(ctx, t.ParentChatID)
			p.scopes["chat:"+t.ParentChatID] = sc
		}
		eligible, scopeRejected = filterScope(eligible, sc)
	}
	if t.IssueID != "" {
		sc, seen := p.scopes["issue:"+t.IssueID]
		if !seen {
			sc = h.issueScope(ctx, t.IssueID)
			p.scopes["issue:"+t.IssueID] = sc
		}
		var dropped []fleetapi.Rejection
		eligible, dropped = filterScope(eligible, sc)
		scopeRejected = append(scopeRejected, dropped...)
	}
	return eligible, scopeRejected
}

// place builds the task's placement options and gate and selects a machine; false
// (with the gate's waits and the waiting note recorded) when none fits now.
func (p *queuedPass) place(ctx context.Context, q *queuedTask) bool {
	h, t := p.h, q.t
	peak := h.expectedPeak(ctx, t.WorkKey, "")
	workPeak := peak
	if workPeak == 0 && q.payload.Agent != "shell" && q.payload.SessionKind != "terminal" {
		workPeak = capacity.UnknownTaskPeakMB
	}
	scope := h.placementScopeOf(ctx, t.ProjectID, t.RepoID, t.Workdir, t.Branch, t.WorkKey)
	popts := h.placementOpts(ctx, scope, peak, t.ID, nil)
	popts.Work.PeakMB = workPeak
	q.gate = h.newGateRun(ctx, &p.fleet, placementAsk{
		automatic: q.automatic, work: taskWork(t.IssueID), subject: taskSubject(t.ID),
		hold:      holdCheck{taskID: t.ID, chatID: t.ParentChatID, text: t.Prompt},
		reserveMB: int(workPeak),
	})
	popts.Gate = q.gate.admit
	var dispatchUnit string
	if t.IssueID != "" {
		var affFn func(store.Worker) float64
		q.affPlan, affFn, dispatchUnit = p.issueAffinity(ctx, t)
		popts.EpicAffinity = affFn
	}
	if q.payload.SessionKind != "terminal" {
		popts = h.withAccounts(ctx, popts, q.payload.Agent, q.payload.AccountID, q.payload.ApprovalMode, q.automatic)
	}
	w, pout, ok := routing.SelectWorkerScored(q.eligible, p.fleet.occupied, q.sel, q.payload.Agent, t.PermissionMode, popts)
	pout.Rejected = append(q.scopeRejected, pout.Rejected...)
	q.pinfo = placementWorkInfo{peak: peak, dispatchUnit: dispatchUnit}
	if !ok {
		*p.waits = append(*p.waits, q.gate.waits()...)
		h.noteWaiting(ctx, taskSubject(t.ID), t.WorkKey, pout, q.pinfo)
		return false
	}
	q.w, q.pout = w, pout
	return true
}

// issueAffinity is an issue task's epic affinity plan and scorer, and the dispatch
// unit of its project.
func (p *queuedPass) issueAffinity(ctx context.Context, t store.Task) (epicAffinityPlan, func(store.Worker) float64, string) {
	h := p.h
	projectID := t.ProjectID
	if projectID == "" {
		if tk, err := h.store.GetIssue(ctx, t.IssueID); err == nil {
			projectID = tk.ProjectID
		}
	}
	if _, loaded := p.projIssues[projectID]; !loaded && projectID != "" {
		p.projIssues[projectID], _ = h.store.ListIssues(ctx, store.IssueFilter{ProjectID: projectID, Limit: 2000})
	}
	affPlan, affFn := h.epicAffinityForIssueWithIssues(ctx, projectID, t.IssueID, p.projIssues[projectID], nil)
	dispatchUnit := p.fleetUnit
	if pr := p.projectOf(ctx, t.ProjectID); pr != nil {
		dispatchUnit = effectiveDispatchUnitForProject(p.fleetUnit, *pr)
	}
	return affPlan, affFn, dispatchUnit
}

// settleAgent fills the account and agent the selected machine runs the task with;
// false when the machine allows no agent or the account must sign in again (the task
// stays queued).
func (p *queuedPass) settleAgent(ctx context.Context, q *queuedTask) bool {
	h := p.h
	if q.payload.AccountID == "" {
		q.payload.AccountID = chosenAccount(q.pout, q.w.ID)
	}
	if q.payload.Agent == "" && q.t.Agent != "shell" && q.payload.SessionKind != "terminal" {
		q.payload.Agent = pickAllowedAgent(q.w, p.providers.idx)
		if q.payload.Agent == "" {
			return false
		}
	}
	// Leave it queued: the account must sign in again first.
	return h.checkAccountLoggedIn(ctx, q.w.ID, q.payload.Agent, q.payload.AccountID) == nil
}

// claim claims the task for the selected machine, as an agent chat where runsAsChat
// says so, and records the placement; false when the claim did not take.
func (p *queuedPass) claim(ctx context.Context, q *queuedTask) bool {
	h, t, w := p.h, q.t, q.w
	// The same work runs the same way whether DispatchTask placed it at once or
	// it waited here: as an agent chat where runsAsChat says so.
	q.asChat = h.runsAsChat(w.ID, t.Origin, t.Mode, q.payload.SessionKind, q.payload.Agent, q.payload.Prompt)
	var claimed bool
	var err error
	if q.asChat {
		claimed, err = h.store.ClaimQueuedTaskAsChat(ctx, t.ID, w.ID, time.Now().UTC(), cause.Scheduler)
	} else {
		claimed, err = h.store.ClaimQueuedTask(ctx, t.ID, w.ID, cause.Scheduler)
	}
	if err != nil || !claimed {
		return false
	}
	p.caps.started(t.ProjectID)
	if t.IssueID != "" {
		q.pinfo.epicAffinity = q.affPlan.explain(w, true)
	}
	h.logPlacement(ctx, taskSubject(t.ID), t.WorkKey, "scheduler", w.ID, q.pout, q.pinfo)
	h.notePlaced(taskSubject(t.ID))
	return true
}

// start fills the machine's shell and repo bindings and starts the claimed task, then
// records the start; false when a fleet pause landed (the task goes back to the queue).
func (p *queuedPass) start(ctx context.Context, q *queuedTask) bool {
	h, t, w := p.h, q.t, q.w
	if q.payload.Shell == "" && (q.payload.Agent == "shell" || q.payload.SessionKind == "terminal") && w.DefaultShell != "" {
		q.payload.Shell = w.DefaultShell
	}
	if q.payload.Agent != "shell" && q.payload.SessionKind != "terminal" {
		q.payload.UseGitBash = w.AgentsUseGitBash
		q.payload.Bindings = h.taskRepoBindings(ctx, t, w.ID)
	}
	if h.fleetPaused(ctx) {
		_, err := h.store.RequeueTask(ctx, t.ID, "", q.pinned, cause.Scheduler)
		h.warnOnErr(err, "scheduler: could not return a claimed task to the queue (fleet paused)", "task_id", t.ID, "worker_id", w.ID)
		return false
	}
	if !p.send(ctx, q) {
		return true
	}
	q.gate.started(w.ID)
	if q.subNote != "" {
		h.recordAttemptSubstitution(ctx, t.ID, t.IssueID, w.ID, q.payload.Agent, q.payload.AccountID, q.subNote, 0)
	}
	if updated, err := h.store.GetTask(ctx, t.ID); err == nil {
		h.recordTaskTransition(ctx, updated, protocol.TaskStatusQueued, cause.Scheduler, "placed on "+w.Name)
		h.broadcastFleetUpdate(protocol.FleetKindTask, updated)
	}
	return true
}

// send starts the claimed task on its machine, as an agent chat or a dispatched task;
// false when it did not start (a failed chat start fails the task, a failed dispatch
// returns it to the queue).
func (p *queuedPass) send(ctx context.Context, q *queuedTask) bool {
	h, t, w := p.h, q.t, q.w
	if q.asChat {
		claimedTask, err := h.store.GetTask(ctx, t.ID)
		if err != nil {
			_, uErr := h.store.UpdateTaskStatus(ctx, t.ID, protocol.TaskStatusFailed, "chat dispatch failed: "+err.Error(), "", nil, cause.Scheduler)
			h.warnOnErr(uErr, "scheduler: could not fail a claimed task", "task_id", t.ID)
		} else {
			_, err = h.startTaskChat(ctx, claimedTask, q.payload, w.ID, cause.Scheduler) // fails the task on error
		}
		if err != nil {
			h.logger.Warn("starting a queued task as an agent chat failed", "task_id", t.ID, "worker_id", w.ID, "err", err)
			return false
		}
		return true
	}
	if err := h.DispatchToWorker(w.ID, q.payload); err != nil {
		h.logger.Warn("dispatch of queued task failed; returning it to the queue",
			"task_id", t.ID, "worker_id", w.ID, "err", err)
		_, rqErr := h.store.RequeueTask(ctx, t.ID, "", q.pinned, cause.Scheduler)
		h.warnOnErr(rqErr, "scheduler: could not return a claimed task to the queue", "task_id", t.ID, "worker_id", w.ID)
		return false
	}
	return true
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

// providerPass is the provider directives one scheduler pass places with, read once.
type providerPass struct {
	idx routing.ProviderIndex
	err error
}

func (h *Hub) loadProviderPass(ctx context.Context) providerPass {
	idx, err := h.loadProviderIndex(ctx)
	if err != nil {
		h.logger.Warn("list provider directives failed", "err", err)
	}
	return providerPass{idx: idx, err: err}
}

// decide is applyProviderPlacement over the pass's directives.
func (p providerPass) decide(agent, accountID string, pinned bool, workers []store.Worker) routing.ProviderDecision {
	if p.err != nil {
		return routing.ProviderDecision{Agent: strings.TrimSpace(agent), AccountID: strings.TrimSpace(accountID)}
	}
	return routing.DecideProvider(p.idx, agent, accountID, pinned, workers)
}
