package observed

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// --- Pending "Adopt when idle" watches -------------------------------------------------

// pendingAdoptState holds hub-side in-memory "Adopt when idle" watches.
type pendingAdoptState struct {
	mu    sync.Mutex
	items map[string]*pendingAdopt // by taskID
}

type pendingAdopt struct {
	taskID     string
	externalID string
	workerID   string
	cause      store.Cause
	cancel     context.CancelFunc
	idleSince  time.Time
	running    bool // adoption RPC in flight
}

// errShuttingDown refuses an "Adopt when idle" armed while the hub shuts down.
var errShuttingDown = errors.New("the hub is shutting down")

// armPendingAdopt arms an "Adopt when idle" watch of t, replacing any earlier one, and
// starts its poll loop. It is false, with nothing armed, when the hub is shutting down
// and the loop cannot start.
func (s *Service) armPendingAdopt(t store.Task, causedBy store.Cause) bool {
	s.pendingAdopts.mu.Lock()
	if s.pendingAdopts.items == nil {
		s.pendingAdopts.items = map[string]*pendingAdopt{}
	}
	if prev := s.pendingAdopts.items[t.ID]; prev != nil {
		prev.cancel()
	}
	wctx, cancel := context.WithCancel(s.d.Lifetime)
	pa := &pendingAdopt{
		taskID:     t.ID,
		externalID: t.ExternalID,
		workerID:   t.WorkerID,
		cause:      causedBy,
		cancel:     cancel,
	}
	s.pendingAdopts.items[t.ID] = pa
	s.pendingAdopts.mu.Unlock()

	s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{TaskID: t.ID, State: "waiting"})
	if s.d.Background.Go(func(context.Context) { s.runPendingAdoptLoop(wctx, pa) }) {
		return true
	}
	s.pendingAdopts.mu.Lock()
	if s.pendingAdopts.items[t.ID] == pa {
		delete(s.pendingAdopts.items, t.ID)
	}
	s.pendingAdopts.mu.Unlock()
	cancel()
	s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
		TaskID: t.ID, State: "canceled", Reason: errShuttingDown.Error(),
	})
	return false
}

// clearPendingAdopt disarms taskID's watch, telling browsers it was canceled for reason
// when broadcastCancel; it reports whether one was armed.
func (s *Service) clearPendingAdopt(taskID string, broadcastCancel bool, reason string) bool {
	s.pendingAdopts.mu.Lock()
	pa := s.pendingAdopts.items[taskID]
	if pa != nil {
		delete(s.pendingAdopts.items, taskID)
		pa.cancel()
	}
	s.pendingAdopts.mu.Unlock()
	if pa != nil && broadcastCancel {
		s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: taskID, State: "canceled", Reason: reason,
		})
	}
	return pa != nil
}

// CancelPendingAdopt cancels an armed "Adopt when idle" for taskID.
func (s *Service) CancelPendingAdopt(taskID string) bool {
	return s.clearPendingAdopt(taskID, true, "Canceled by user")
}

// PendingAdopts returns task IDs currently armed with "Adopt when idle".
func (s *Service) PendingAdopts() []string {
	s.pendingAdopts.mu.Lock()
	defer s.pendingAdopts.mu.Unlock()
	out := make([]string, 0, len(s.pendingAdopts.items))
	for id := range s.pendingAdopts.items {
		out = append(out, id)
	}
	return out
}

// CancelMachineAdopts cancels all armed adopts for a worker that disconnected so they
// never fire unexpectedly hours later on reconnect.
func (s *Service) CancelMachineAdopts(workerID, reason string) {
	s.pendingAdopts.mu.Lock()
	var ids []string
	for id, pa := range s.pendingAdopts.items {
		if pa.workerID == workerID {
			ids = append(ids, id)
			delete(s.pendingAdopts.items, id)
			pa.cancel()
		}
	}
	s.pendingAdopts.mu.Unlock()
	for _, id := range ids {
		s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: id, State: "canceled", Reason: reason,
		})
	}
}

// OnAdoptCheck is called whenever an observed task updates status: if an armed "Adopt
// when idle" sees the session exit (completed), it triggers immediately.
func (s *Service) OnAdoptCheck(taskID string, status protocol.TaskStatus) {
	s.pendingAdopts.mu.Lock()
	pa := s.pendingAdopts.items[taskID]
	if pa == nil {
		s.pendingAdopts.mu.Unlock()
		return
	}
	if status == protocol.TaskStatusRunning || status == protocol.TaskStatusWaitingInput {
		pa.idleSince = time.Time{}
		s.pendingAdopts.mu.Unlock()
		return
	}
	if status == protocol.TaskStatusCompleted && !pa.running {
		pa.running = true
		s.pendingAdopts.mu.Unlock()
		s.d.Background.Go(func(ctx context.Context) { s.tryCompletePendingAdopt(ctx, pa, false) })
		return
	}
	s.pendingAdopts.mu.Unlock()
}

// runPendingAdoptLoop polls the daemon while an "Adopt when idle" is armed, enforcing a
// brief settle window (~1.5s) once idle with 0 active jobs before stopping/adopting.
func (s *Service) runPendingAdoptLoop(ctx context.Context, pa *pendingAdopt) {
	poll := max(s.adoptSettle()/2, 50*time.Millisecond)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.pollPendingAdopt(ctx, pa) {
				return
			}
		}
	}
}

// pollPendingAdopt is one tick of an armed watch: it asks the machine for the session's
// state and adopts once it has exited or stayed idle for the settle window. It reports
// true when the watch is over.
func (s *Service) pollPendingAdopt(ctx context.Context, pa *pendingAdopt) bool {
	s.pendingAdopts.mu.Lock()
	cur := s.pendingAdopts.items[pa.taskID]
	busy := cur != pa || pa.running
	s.pendingAdopts.mu.Unlock()
	if busy {
		return cur != pa
	}
	t, err := s.d.Store.GetTask(ctx, pa.taskID)
	if err != nil {
		s.clearPendingAdopt(pa.taskID, true, "Session no longer exists")
		return true
	}
	res, err := s.requestAdopt(ctx, t, false)
	if err != nil {
		return false // transient; disconnect handler cancels if worker drops
	}
	if res.OK {
		// External process already exited: adopt right away (no settle wait).
		s.pendingAdopts.mu.Lock()
		if s.pendingAdopts.items[pa.taskID] != pa || pa.running {
			s.pendingAdopts.mu.Unlock()
			return true
		}
		pa.running = true
		s.pendingAdopts.mu.Unlock()
		s.completePendingAdoptWithResult(ctx, pa, t, res)
		return true
	}
	if !res.CanStop {
		s.clearPendingAdopt(pa.taskID, true, cmp.Or(res.Reason, "Close the session in its app first"))
		return true
	}
	if !isAdoptIdle(res) {
		s.pendingAdopts.mu.Lock()
		pa.idleSince = time.Time{}
		s.pendingAdopts.mu.Unlock()
		return false
	}
	return s.settlePendingAdopt(ctx, pa)
}

// settlePendingAdopt runs once the session is idle: it starts the settle window, or
// stops and adopts the session once the window has passed. It reports true when the
// watch is gone.
func (s *Service) settlePendingAdopt(ctx context.Context, pa *pendingAdopt) bool {
	now := time.Now()
	s.pendingAdopts.mu.Lock()
	if s.pendingAdopts.items[pa.taskID] != pa {
		s.pendingAdopts.mu.Unlock()
		return true
	}
	if pa.idleSince.IsZero() {
		pa.idleSince = now
		s.pendingAdopts.mu.Unlock()
		return false
	}
	settled := now.Sub(pa.idleSince) >= s.adoptSettle()
	if !settled || pa.running {
		s.pendingAdopts.mu.Unlock()
		return false
	}
	pa.running = true
	s.pendingAdopts.mu.Unlock()
	s.tryCompletePendingAdopt(ctx, pa, true)
	return false
}

// tryCompletePendingAdopt asks the machine to hand over the session (stopping it when
// stopIfLive) and adopts it; a refusal disarms the watch when the session cannot be
// stopped and keeps waiting otherwise.
func (s *Service) tryCompletePendingAdopt(ctx context.Context, pa *pendingAdopt, stopIfLive bool) {
	t, err := s.d.Store.GetTask(ctx, pa.taskID)
	if err != nil {
		s.clearPendingAdopt(pa.taskID, true, "Session no longer exists")
		return
	}
	res, err := s.requestAdopt(ctx, t, stopIfLive)
	if err != nil {
		s.resumePendingAdopt(pa)
		return
	}
	if !res.OK {
		// If it became busy again or failed to stop, keep waiting only if still stoppable.
		if !res.CanStop && (res.Live || res.LockHeld) {
			s.clearPendingAdopt(pa.taskID, true, res.Reason)
			return
		}
		s.resumePendingAdopt(pa)
		return
	}
	s.completePendingAdoptWithResult(ctx, pa, t, res)
}

// resumePendingAdopt puts a watch whose adoption attempt failed back to waiting for idle.
func (s *Service) resumePendingAdopt(pa *pendingAdopt) {
	s.pendingAdopts.mu.Lock()
	pa.running = false
	pa.idleSince = time.Time{}
	s.pendingAdopts.mu.Unlock()
}

// completePendingAdoptWithResult adopts the watched session the machine handed over,
// disarms the watch and tells browsers how it ended.
func (s *Service) completePendingAdoptWithResult(ctx context.Context, pa *pendingAdopt, t store.Task, res protocol.ObservedAdoptResult) {
	cs, err := s.finishAdopt(cause.With(ctx, pa.cause), t, res, true)
	s.clearPendingAdopt(pa.taskID, false, "")
	if err != nil {
		s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
			TaskID: pa.taskID, State: "failed", Reason: err.Error(),
		})
		return
	}
	s.d.Browsers.Broadcast(protocol.FleetKindObservedAdopt, ObservedAdoptUpdate{
		TaskID: pa.taskID, State: "adopted", ChatID: cs.ID, ChatSID: cs.SID,
	})
}
