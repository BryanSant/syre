package directive

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// ProjectPaused reports an active autopilot.pause on the project.
func (s *Service) ProjectPaused(ctx context.Context, projectID string) bool {
	if s == nil || s.store == nil || projectID == "" {
		return false
	}
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{
		Target: projectID, Kind: store.DirectiveAutopilotPause, ActiveOnly: true, Now: s.Clock(), Limit: 20,
	})
	return err == nil && len(list) > 0
}

// machineCap is what the active machine directives on one machine say to placement.
type machineCap struct {
	skip bool
	max  *int
}

// ApplyMachines drops paused, drained, or 0-throttled machines and returns any
// active machine.throttle max_concurrency caps per worker ID.
// workers.drained is a separate flag and is not changed here.
func (s *Service) ApplyMachines(ctx context.Context, workers []store.Worker) ([]store.Worker, map[string]int) {
	if len(workers) == 0 {
		return workers, nil
	}
	byID, err := s.machineCaps(ctx)
	if err != nil {
		s.logger.Warn("list directives for scheduling failed", "err", err)
		return nil, nil
	}
	if len(byID) == 0 {
		return workers, nil
	}
	out := make([]store.Worker, 0, len(workers))
	caps := map[string]int{}
	for _, w := range workers {
		c := byID[w.ID]
		if c == nil {
			out = append(out, w)
			continue
		}
		if c.skip {
			s.machines.NoteBlock(w.ID, "machine.pause_or_drain", "", "paused or draining by a directive")
			continue
		}
		if c.max != nil {
			if *c.max <= 0 {
				continue
			}
			caps[w.ID] = *c.max
		}
		out = append(out, w)
	}
	return out, caps
}

// machineCaps folds the active machine directives into one cap per machine: pause or
// drain skips it, the lowest throttle caps it.
func (s *Service) machineCaps(ctx context.Context) (map[string]*machineCap, error) {
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{ActiveOnly: true, Now: s.Clock(), Limit: 1000})
	if err != nil {
		return nil, err
	}
	byID := map[string]*machineCap{}
	for _, d := range list {
		if !strings.HasPrefix(d.Kind, "machine.") || !d.ActiveAt(s.Clock()) {
			continue
		}
		c := byID[d.Target]
		if c == nil {
			c = &machineCap{}
			byID[d.Target] = c
		}
		switch d.Kind {
		case store.DirectiveMachinePause, store.DirectiveMachineDrain:
			c.skip = true
		case store.DirectiveMachineThrottle:
			if d.Params.MaxConcurrency == nil {
				continue
			}
			v := *d.Params.MaxConcurrency
			if c.max == nil || v < *c.max {
				c.max = &v
			}
		}
	}
	return byID, nil
}

// suspendsRunning reports an active machine.pause with suspend_running on workerID.
func (s *Service) suspendsRunning(ctx context.Context, workerID string) bool {
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{
		Target: workerID, Kind: store.DirectiveMachinePause, ActiveOnly: true, Now: s.Clock(), Limit: 50,
	})
	if err != nil {
		return false
	}
	for _, d := range list {
		if d.Params.SuspendRunning && d.ActiveAt(s.Clock()) {
			return true
		}
	}
	return false
}

// suspendMachine suspends workerID's running tasks and busy chats for a directive.
func (s *Service) suspendMachine(ctx context.Context, workerID string) {
	ctx = cause.With(ctx, Cause)
	tasks, chats := s.sessions.OnMachine(ctx, workerID)
	for _, t := range tasks {
		if !s.sessions.Suspendable(t) || t.Status == protocol.TaskStatusSuspended {
			continue
		}
		if err := s.sessions.SuspendTask(ctx, t, store.SuspendedByDirective); err != nil {
			s.logger.Warn("directive suspend failed", "worker_id", workerID, "task_id", t.ID, "err", err)
		}
	}
	for _, cs := range chats {
		if !cs.Status.Busy() {
			continue
		}
		if err := s.sessions.SuspendChat(ctx, cs, store.SuspendedByDirective); err != nil {
			s.logger.Warn("directive suspend chat failed", "worker_id", workerID, "chat_id", cs.ID, "err", err)
		}
	}
}

// resumeSessions resumes the sessions a directive suspended on workerID, unless another
// suspend_running pause is still active there.
func (s *Service) resumeSessions(ctx context.Context, workerID string) {
	if s.suspendsRunning(ctx, workerID) {
		return
	}
	tasks, chats := s.sessions.OnMachine(ctx, workerID)
	for _, t := range tasks {
		if t.Status == protocol.TaskStatusSuspended && t.SuspendedBy == store.SuspendedByDirective {
			if err := s.sessions.ResumeTask(ctx, t); err != nil {
				s.logger.Warn("directive resume failed", "worker_id", workerID, "task_id", t.ID, "err", err)
			}
		}
	}
	for _, cs := range chats {
		if cs.Status == protocol.ChatStatusSuspended && cs.SuspendedBy == store.SuspendedByDirective {
			if err := s.sessions.ResumeChat(ctx, cs); err != nil {
				s.logger.Warn("directive resume chat failed", "worker_id", workerID, "chat_id", cs.ID, "err", err)
			}
		}
	}
}

// DeliverMachine pushes link's machine its active directives and, when a
// suspend_running pause is still active, freezes managed sessions again (a reconnect
// re-adopts them as running).
func (s *Service) DeliverMachine(ctx context.Context, link fleet.Link) {
	if payload, ok := s.machinePayload(ctx, link.Machine); ok {
		_ = s.links.SendOn(link, protocol.MsgWorkerDirectives, payload) // a busy or gone link gets them on its next hello
	}
	if s.suspendsRunning(ctx, link.Machine) {
		s.suspendMachine(ctx, link.Machine)
	}
}

// PushMachine pushes workerID its active directives when it is linked.
func (s *Service) PushMachine(ctx context.Context, workerID string) {
	if !s.links.Linked(workerID) {
		return
	}
	if payload, ok := s.machinePayload(ctx, workerID); ok {
		_ = s.links.Send(workerID, protocol.MsgWorkerDirectives, payload) // a busy or gone link gets them on its next hello
	}
}

// machinePayload is the worker.directives message for workerID: its active machine
// directives, policy, agent pins and policy lifts. ok is false when its directives
// could not be listed.
func (s *Service) machinePayload(ctx context.Context, workerID string) (protocol.WorkerDirectivesPayload, bool) {
	now := s.Clock()
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{
		Target: workerID, ActiveOnly: true, Now: now, Limit: 100,
	})
	if err != nil {
		s.logger.Warn("list worker directives failed", "worker_id", workerID, "err", err)
		return protocol.WorkerDirectivesPayload{}, false
	}
	payload := protocol.WorkerDirectivesPayload{Directives: []protocol.WorkerDirective{}}
	for _, d := range list {
		if !strings.HasPrefix(d.Kind, "machine.") || !d.ActiveAt(now) {
			continue
		}
		payload.Directives = append(payload.Directives, protocol.WorkerDirective{
			ID: d.ID, SID: d.SID, Kind: d.Kind, Until: d.Until,
			Params: protocol.WorkerDirectiveParams{
				MaxConcurrency: d.Params.MaxConcurrency,
				CPUCeilingPct:  d.Params.CPUCeilingPct,
				SuspendRunning: d.Params.SuspendRunning,
				Guardrails:     d.Params.Guardrails,
			},
		})
	}
	if w, err := s.store.GetWorker(ctx, workerID); err == nil {
		payload.Policy = s.machines.Policy(w)
		payload.AgentPins = s.machines.Pins(ctx, w)
	}
	payload.PolicyLifts = s.machines.Lifts(ctx, workerID)
	return payload, true
}

// FleetPhrase is the pulse notable for one machine: pause beats drain
// beats throttle. A workers.drained flag still reads "drained" when no drain
// directive is active. loc formats until as HH:MM.
func FleetPhrase(w store.Worker, dirs []store.Directive, now time.Time, loc *time.Location) string {
	var pauseUntil, drainUntil *time.Time
	pause, drain := false, false
	pauseOpen, drainOpen := false, false
	var throttleMax *int
	var throttleUntil *time.Time
	throttleOpen := false
	for i := range dirs {
		d := dirs[i]
		if d.Target != w.ID || !d.ActiveAt(now) {
			continue
		}
		switch d.Kind {
		case store.DirectiveMachinePause:
			pause = true
			if d.Until == nil {
				pauseOpen = true
			} else {
				pauseUntil = soonerUntil(pauseUntil, d.Until)
			}
		case store.DirectiveMachineDrain:
			drain = true
			if d.Until == nil {
				drainOpen = true
			} else {
				drainUntil = soonerUntil(drainUntil, d.Until)
			}
		case store.DirectiveMachineThrottle:
			if d.Params.MaxConcurrency == nil {
				continue
			}
			v := *d.Params.MaxConcurrency
			if throttleMax == nil || v < *throttleMax {
				n := v
				throttleMax = &n
				throttleUntil = d.Until
				throttleOpen = d.Until == nil
			} else if v == *throttleMax {
				if d.Until == nil {
					throttleOpen = true
				} else {
					throttleUntil = soonerUntil(throttleUntil, d.Until)
				}
			}
		}
	}
	switch {
	case pause:
		if pauseOpen {
			pauseUntil = nil
		}
		return "paused" + UntilClock(pauseUntil, loc)
	case drain || w.Drained:
		if drain {
			if drainOpen {
				drainUntil = nil
			}
			return "drained" + UntilClock(drainUntil, loc)
		}
		return "drained"
	case throttleMax != nil:
		if throttleOpen {
			throttleUntil = nil
		}
		return fmt.Sprintf("throttled max=%d", *throttleMax) + UntilClock(throttleUntil, loc)
	default:
		return ""
	}
}

// soonerUntil keeps the earliest deadline. A nil until (open-ended) does not
// replace a concrete one: the phrase names the soonest time the restriction lifts.
func soonerUntil(cur, next *time.Time) *time.Time {
	if next == nil {
		return cur
	}
	if cur == nil || next.Before(*cur) {
		return next
	}
	return cur
}

// UntilClock is " until HH:MM" of t in loc (time.Local when nil), "" when t is nil.
func UntilClock(t *time.Time, loc *time.Location) string {
	if t == nil {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	return " until " + t.In(loc).Format("15:04")
}
