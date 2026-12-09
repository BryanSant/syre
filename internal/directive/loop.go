package directive

import (
	"context"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/store"
)

// kickLoop wakes the expiry loop so it re-arms its timer.
func (s *Service) kickLoop() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run expires directives at until until ctx ends. One timer is reset to the next
// warning or expiry; a reaper pass covers a missed tick or a clock jump.
func (s *Service) Run(ctx context.Context) {
	timer := time.NewTimer(s.nextDelay(ctx))
	defer timer.Stop()
	reap := time.NewTicker(reapEvery)
	defer reap.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
			rearmTimer(timer, s.nextDelay(ctx))
		case <-timer.C:
			s.Sweep(ctx)
			rearmTimer(timer, s.nextDelay(ctx))
		case <-reap.C:
			s.Sweep(ctx)
			rearmTimer(timer, s.nextDelay(ctx))
		}
	}
}

// rearmTimer resets timer to d. The caller must not also be receiving on timer.C.
func rearmTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

// nextDelay is the loop timer's next wait: nextWake, or a second when something is
// already due.
func (s *Service) nextDelay(ctx context.Context) time.Duration {
	d := s.nextWake(ctx, s.Clock())
	if d <= 0 {
		// Something is already due. A short delay retries a failed expire
		// without spinning the loop.
		return time.Second
	}
	return d
}

// nextWake is the wait until the next warning (until−5m) or expiry.
// Zero means a directive is already due. An idle fleet waits idleDelay.
func (s *Service) nextWake(ctx context.Context, now time.Time) time.Duration {
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{OpenOnly: true, Limit: 1000})
	if err != nil {
		return idleDelay
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var next time.Time
	for _, d := range list {
		if d.Until == nil || d.EndedAt != nil {
			continue
		}
		if !now.Before(*d.Until) {
			return 0
		}
		wake := *d.Until
		if !warned(s.warned, d.ID) {
			if warnAt := d.Until.Add(-warnBefore); now.Before(warnAt) {
				wake = warnAt
			}
		}
		if next.IsZero() || wake.Before(next) {
			next = wake
		}
	}
	if next.IsZero() {
		return idleDelay
	}
	wait := next.Sub(now)
	if wait < 0 {
		return 0
	}
	return wait
}

// warned reports whether id is in m.
func warned(m map[string]struct{}, id string) bool {
	_, ok := m[id]
	return ok
}

// passStep is one directive a pass acts on: expire it, or warn that it expires soon.
type passStep struct {
	d      store.Directive
	expire bool
}

// Sweep runs one expiry pass now (the loop runs one at each timer tick and reap): it
// warns once inside the last five minutes and expires directives whose until has passed. A clock jump past until expires and notifies expiry only (the missed
// warning is not sent). Safe for the timer and the reaper to call together: ending a
// directive is idempotent and the warning is marked once.
func (s *Service) Sweep(ctx context.Context) {
	todo, ok := s.passSteps(ctx)
	if !ok {
		return
	}
	for _, st := range todo {
		if st.expire {
			s.expire(ctx, st.d)
			continue
		}
		s.notifyClock(ctx, st.d, false)
	}
}

// passSteps lists, under mu, the directives to expire and to warn about now, marks the
// warnings sent and forgets the warnings of directives no longer open. ok is false when
// the open directives could not be listed.
func (s *Service) passSteps(ctx context.Context) ([]passStep, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Clock()
	list, err := s.store.ListDirectives(ctx, store.DirectiveFilter{OpenOnly: true, Limit: 1000})
	if err != nil {
		return nil, false
	}
	var todo []passStep
	open := map[string]struct{}{}
	for _, d := range list {
		open[d.ID] = struct{}{}
		if d.Until == nil {
			continue
		}
		if !now.Before(*d.Until) {
			todo = append(todo, passStep{d: d, expire: true})
			continue
		}
		warnAt := d.Until.Add(-warnBefore)
		if !now.Before(warnAt) && !warned(s.warned, d.ID) {
			s.warned[d.ID] = struct{}{}
			todo = append(todo, passStep{d: d})
		}
	}
	for id := range s.warned {
		if _, ok := open[id]; !ok {
			delete(s.warned, id)
		}
	}
	return todo, true
}

// expire ends d as the directive engine and wakes the board pulse when it did.
func (s *Service) expire(ctx context.Context, d store.Directive) {
	ctx = cause.With(context.WithoutCancel(ctx), Cause)
	cur, changed, err := s.close(ctx, d.ID, "system", actionExpired, AuditExpire)
	if err != nil || !changed {
		return
	}
	s.notifyClock(ctx, cur, true)
}

// notifyClock wakes the board pulse: d is expiring soon, or expired.
func (s *Service) notifyClock(ctx context.Context, d store.Directive, expired bool) {
	word := "expiring"
	if expired {
		word = "expired"
	}
	projectID := ""
	if d.Kind == store.DirectiveAutopilotPause {
		projectID = d.Target
	}
	s.hub.NotifyExpiring(ctx, projectID, "", fmt.Sprintf("directive %s (%s) %s", d.SID, d.Kind, word))
}
