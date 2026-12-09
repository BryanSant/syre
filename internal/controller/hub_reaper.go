package controller

import (
	"context"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// RunReaper periodically marks workers with missed heartbeats offline and applies orphan policies.
// It returns when ctx is canceled or the hub shuts down.
func (h *Hub) RunReaper(ctx context.Context) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.wg.Add(1)
	h.mu.Unlock()
	defer h.wg.Done()
	var wakeWG sync.WaitGroup
	defer wakeWG.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(h.ctx, stop)()

	// Decided delegations wait out their grace period across restarts.
	h.questions.ResumeDelegations(ctx)
	// External MCP orchestrators get only pulses recorded from now on (pulse.go).
	h.restorePulseCursor(ctx)
	// Shed cooldowns live in memory; rebuild them from recent attempts (guardrails.go).
	h.restoreShedCooldowns(ctx)
	// Hub wake detection: a grace for links to re-attach after a sleep (hub_wake.go).
	wakeWG.Go(func() { h.wakeLoop(ctx) })
	// Display names for people (people.go): looked up in the background, never on a request.
	wakeWG.Go(func() { h.peopleLoop(ctx) })
	// Self-update (internal/fleetupdate): release checks and machine updates.
	wakeWG.Go(func() { h.updates.Run(ctx) })
	// Coding-agent CLI auto-updates (internal/agentupdate): per-(worker, agent) upgrades.
	wakeWG.Go(func() { h.agentUpdates.Run(ctx) })
	// Stall handling (internal/stall): the quiet clock, declared waits and the ladder.
	wakeWG.Go(func() { h.stalls.Run(ctx) })

	interval := h.ReapInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			// After a hub wake every machine looks stale: give links the grace to
			// re-attach first (hub_wake.go). Real-time deadlines still apply.
			if !h.checkWake(now) && !h.sleepWake.active(now) {
				h.reapStaleWorkers(ctx)
			}
			h.sweepControl(ctx, now.UTC())
			h.expireIssueLeases(ctx, now.UTC())
			h.sweepIssueCheckoutsSoon(now.UTC())
			h.sweepTaskMCP(ctx)
		}
	}
}

func (h *Hub) reapStaleWorkers(ctx context.Context) {
	timeout := h.StaleWorkerTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cutoff := time.Now().UTC().Add(-timeout)
	staleIDs, err := h.store.MarkStaleWorkersOffline(ctx, cutoff)
	if err != nil || len(staleIDs) == 0 {
		return
	}
	for _, wid := range staleIDs {
		h.logger.Warn("marking stale worker offline", "worker_id", wid)
		h.mu.Lock()
		if wc, ok := h.workers[wid]; ok {
			wc.cancel()
			delete(h.workers, wid)
		}
		h.mu.Unlock()
		h.subscriptions.ForgetKeeper(wid)
		h.subscriptions.AssignKeepersSoon()

		if w, err := h.store.GetWorker(ctx, wid); err == nil {
			// The view, as every worker update: the UI reads an absent field as cleared.
			h.broadcastFleetUpdate(protocol.FleetKindWorker, toWorkerView(w, 0, nil))
		}
		h.handleOrphanTasks(ctx, wid)
	}
}

func (h *Hub) handleOrphanTasks(ctx context.Context, workerID string) {
	tasks, err := h.store.ListLiveWorkerTasks(ctx, workerID)
	if err != nil {
		return
	}
	requeued := false
	defer func() {
		if requeued {
			h.kickScheduler()
		}
	}()
	for _, t := range tasks {
		if protocol.IsTerminalTaskStatus(t.Status) || t.Status == protocol.TaskStatusQueued {
			continue
		}
		// Issue-backed tasks are governed by the issue's lease TTL and orphan policy
		// (expireIssueLeases); leave them alone until the lease expires.
		if h.isTaskLeasedIssue(ctx, t) {
			continue
		}
		// The user's open chat session outlives its machine's absence: the chat takes
		// turns again when the machine is back (a turn it lost fails then, in the chat:
		// failInterruptedChats), and ends when the machine is removed.
		if isDirectChatSession(t) {
			continue
		}
		h.forgetTask(t.ID)
		// Passively discovered external sessions should never turn red ("failed") on daemon disconnect.
		if t.Origin == protocol.TaskOriginExternal {
			if _, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusCompleted, "external session detached", "", nil, cause.Reaper); err != nil {
				h.logger.Warn("reaper: could not end a detached observed session", "task_id", t.ID, "err", err)
			}
			continue
		}
		if t.OrphanPolicy == protocol.OrphanPolicyRequeue {
			if h.requeueOrphan(ctx, t, "requeued after worker disconnect") {
				requeued = true
			}
			continue
		}
		h.markTaskLostAttempt(ctx, t)
		code := -1
		if _, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusFailed, "worker went offline while task was active", "", &code, cause.Reaper); err != nil {
			h.logger.Warn("reaper: could not fail a task its machine dropped", "task_id", t.ID, "err", err)
		}
	}
}

// requeueOrphan returns a task whose worker lost it to the queue (its automatic
// restart), unless a hold covers it: nothing automatic may happen on a held scope, so it
// fails with the hold's explanation instead. It reports whether the task was requeued.
func (h *Hub) requeueOrphan(ctx context.Context, t store.Task, summary string) bool {
	h.markTaskLostAttempt(ctx, t)
	if hold, ok := h.holdBlocking(ctx, holdCheck{workerID: t.WorkerID, taskID: t.ID, chatID: t.ParentChatID, text: t.Prompt, restart: true}); ok {
		code := -1
		if _, err := h.setTaskStatus(ctx, t.ID, protocol.TaskStatusFailed,
			"not requeued automatically: "+hold.Summary+" (hold "+hold.SID+")", "", &code,
			store.Cause{Actor: store.ActorSystem, Source: "reaper", Confidence: store.ConfidenceCertain, HoldID: hold.ID}); err != nil {
			h.logger.Warn("reaper: could not fail a held orphan task", "task_id", t.ID, "err", err)
		}
		return false
	}
	// Keep the dead worker only when the task was explicitly pinned to it; otherwise the
	// scheduler may place it on any matching worker.
	_, _, pinned, _ := h.taskStartSpec(ctx, t)
	ok, _ := h.store.RequeueTask(ctx, t.ID, summary, pinned, cause.Scheduler)
	if updated, err := h.store.GetTask(ctx, t.ID); err == nil {
		if ok {
			h.recordTaskTransition(ctx, updated, t.Status, cause.Scheduler, summary)
		}
		h.broadcastFleetUpdate(protocol.FleetKindTask, updated)
	}
	return ok
}

// scheduleLostTaskCheck re-examines taskIDs after LostTaskGrace and reconciles
// any that the worker still does not report as active.
func (h *Hub) scheduleLostTaskCheck(wc *workerConn, taskIDs []string) {
	if len(taskIDs) == 0 {
		return
	}
	grace := h.LostTaskGrace
	if grace <= 0 {
		grace = 45 * time.Second
	}
	after := h.lostTaskAfter
	if after == nil {
		after = time.After
	}
	ids := append([]string(nil), taskIDs...)
	h.goBackground(func(ctx context.Context) {
		select {
		case <-ctx.Done():
			return
		case <-after(grace):
		}
		h.reconcileLostTasks(ctx, wc, ids)
	})
}

// reconcileLostTasks marks tasks lost that a still-connected worker no longer
// reports and that have not reached a terminal status. Tasks with the requeue
// orphan policy go back to the queue; others fail with exit code -1. If the
// worker disconnected meanwhile, the reaper's orphan handling owns the tasks.
func (h *Hub) reconcileLostTasks(ctx context.Context, wc *workerConn, taskIDs []string) {
	// After a hub wake this connection may be one the hub has not noticed is dead yet, and
	// a re-attached daemon may still be replaying the final statuses of these tasks: wait
	// for the wake grace and the replay first.
	if h.inWakeGrace(wc.id) {
		h.sleepWake.wait(ctx, wc.id)
	}
	if !h.waitReplay(ctx, wc) {
		return
	}
	h.mu.RLock()
	current := h.workers[wc.id] == wc
	h.mu.RUnlock()
	if !current {
		return
	}
	kick := false
	for _, id := range taskIDs {
		wc.mu.Lock()
		active := wc.activeTasks[id]
		wc.mu.Unlock()
		if active {
			continue
		}
		t, err := h.store.GetTask(ctx, id)
		if err != nil || t.WorkerID != wc.id || t.Origin == protocol.TaskOriginExternal || isChatTask(t) ||
			t.Status == protocol.TaskStatusQueued || protocol.IsTerminalTaskStatus(t.Status) {
			continue
		}
		h.logger.Warn("worker no longer reports task; reconciling as lost", "task_id", id, "worker_id", wc.id, "status", t.Status)
		h.forgetTask(id)
		if t.OrphanPolicy == protocol.OrphanPolicyRequeue {
			if h.requeueOrphan(ctx, t, "requeued: worker no longer reports the task") {
				kick = true
			}
			continue
		}
		h.markTaskLostAttempt(ctx, t)
		code := -1
		if _, err := h.setTaskStatus(ctx, id, protocol.TaskStatusFailed, "task lost: worker no longer reports it", "", &code, cause.Reaper); err != nil {
			h.logger.Warn("reaper: could not fail a lost task", "task_id", id, "err", err)
		}
		kick = true // capacity freed
	}
	if kick {
		h.kickScheduler()
	}
}
