package chat

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// Usage refresh schedule (SYR-1KR5E). Every account's usage is read on its own clock,
// drawn at random so accounts and machines never poll in step:
//
//   - usage that arrives with an agent's own traffic (a chat's rate_limit event, an
//     outside session's transcript, a reading shared by another machine) is a rider: it
//     is used at once and pushes the next poll out to random(40-80 min);
//   - an idle account is polled random(40-80 min) after its last check;
//   - an agent running outside Syre with no usage in its transcripts pulls the next poll
//     in to random(10-30 min) after the last check (SYR-MTW39);
//   - an explicit refresh polls as soon as UsageManualFloor allows;
//   - a usage service that asked to wait (429) is not polled before then, plus jitter.
const (
	UsageIdleMin   = 40 * time.Minute
	UsageIdleMax   = 80 * time.Minute
	UsageActiveMin = 10 * time.Minute
	UsageActiveMax = 30 * time.Minute
	// UsageManualFloor is how soon after a check an explicit refresh may poll again.
	UsageManualFloor = 5 * time.Minute
	// usageBlockJitter is the most random time added after a usage service's wait.
	usageBlockJitter = 5 * time.Minute
	// DefaultUsageStartSpread spreads the first poll of accounts with nothing saved over
	// syred's first minutes, so a start doesn't poll every account at once (SYR-3DK32).
	DefaultUsageStartSpread = 2 * time.Minute
)

// UsageSchedule keeps when each account's usage was last read and when it is next due.
// It is safe for concurrent use.
type UsageSchedule struct {
	now func() time.Time
	// between returns a random duration in [lo, hi].
	between func(lo, hi time.Duration) time.Duration
	// spread bounds the random first delay of an account never seen (0: due at once).
	spread time.Duration

	mu    sync.Mutex
	slots map[string]*usageSlot
}

// usageSlot is one account's schedule.
type usageSlot struct {
	// last is the last check or rider; zero when never.
	last time.Time
	next time.Time
	// curious marks next as pulled in by outside activity since last: it is drawn once
	// per check, so repeated activity reports don't bias it toward the low bound.
	curious bool
	// rider is when usage last came with the agent's own traffic: activity then needs no
	// extra poll (the traffic reports usage as it goes).
	rider time.Time
}

// UsageScheduleOptions configures NewUsageSchedule; zero values take the defaults.
type UsageScheduleOptions struct {
	Now func() time.Time
	// Between returns a random duration in [lo, hi] (tests make it deterministic).
	Between func(lo, hi time.Duration) time.Duration
	// StartSpread bounds the random first delay of an account with nothing saved; 0
	// makes such an account due at once.
	StartSpread time.Duration
}

// NewUsageSchedule returns an empty schedule.
func NewUsageSchedule(opts UsageScheduleOptions) *UsageSchedule {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Between == nil {
		opts.Between = randBetween
	}
	return &UsageSchedule{now: opts.Now, between: opts.Between, spread: opts.StartSpread, slots: map[string]*usageSlot{}}
}

// randBetween returns a uniformly random duration in [lo, hi].
func randBetween(lo, hi time.Duration) time.Duration {
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(rand.Int64N(int64(hi-lo)+1))
}

// slotLocked returns id's slot, creating it (due within the start spread) when new.
func (s *UsageSchedule) slotLocked(id string) *usageSlot {
	sl := s.slots[id]
	if sl == nil {
		sl = &usageSlot{next: s.now()}
		if s.spread > 0 {
			sl.next = sl.next.Add(s.between(0, s.spread))
		}
		s.slots[id] = sl
	}
	return sl
}

// Due reports whether id's usage should be read now.
func (s *UsageSchedule) Due(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.now().Before(s.slotLocked(id).next)
}

// Next returns when id's usage is next due.
func (s *UsageSchedule) Next(id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slotLocked(id).next
}

// Last returns when id's usage was last read (zero when never).
func (s *UsageSchedule) Last(id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sl := s.slots[id]; sl != nil {
		return sl.last
	}
	return time.Time{}
}

// Checked records a poll of id's usage: the next one is random(40-80 min) away.
func (s *UsageSchedule) Checked(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sl := s.slotLocked(id)
	sl.last, sl.curious = now, false
	sl.next = now.Add(s.between(UsageIdleMin, UsageIdleMax))
}

// Retry records a poll that brought no usage back (a timeout, a service error): it is
// tried again sooner, random(10-30 min) away, unless something already set a later time
// (a service that asked to wait).
func (s *UsageSchedule) Retry(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sl := s.slotLocked(id)
	sl.last, sl.curious = now, false
	if next := now.Add(s.between(UsageActiveMin, UsageActiveMax)); next.After(sl.next) || !sl.next.After(now) {
		sl.next = next
	}
}

// Rider records usage that arrived with an agent's own traffic at `at` (zero: now): no
// poll is needed for random(40-80 min) after it. A later poll already scheduled stays.
func (s *UsageSchedule) Rider(id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if at.IsZero() || at.After(now) {
		at = now
	}
	sl := s.slotLocked(id)
	if at.After(sl.last) {
		sl.last = at
	}
	if at.After(sl.rider) {
		sl.rider = at
	}
	sl.curious = false
	if next := at.Add(s.between(UsageIdleMin, UsageIdleMax)); next.After(sl.next) {
		sl.next = next
	}
}

// Active records that id's agent runs where Syre can see it but its usage isn't
// reported (an outside session whose transcript carries none): the next poll comes no
// later than random(10-30 min) after the last check. It reports whether that moved it.
func (s *UsageSchedule) Active(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.slotLocked(id)
	if sl.curious || sl.last.IsZero() {
		return false // already pulled in since the last check, or due anyway
	}
	if !sl.rider.IsZero() && s.now().Sub(sl.rider) < UsageActiveMax {
		return false // its sessions report usage themselves
	}
	sl.curious = true
	if next := sl.last.Add(s.between(UsageActiveMin, UsageActiveMax)); next.Before(sl.next) {
		sl.next = next
		return true
	}
	return false
}

// Expedite asks for id's usage as soon as UsageManualFloor after the last check allows
// (an explicit refresh) and reports whether it is due now.
func (s *UsageSchedule) Expedite(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sl := s.slotLocked(id)
	soonest := now
	if !sl.last.IsZero() {
		if f := sl.last.Add(UsageManualFloor); f.After(soonest) {
			soonest = f
		}
	}
	if soonest.Before(sl.next) {
		sl.next = soonest
	}
	return !now.Before(sl.next)
}

// Block holds id's polls off until a usage service's wait ends, plus random extra time
// so machines told the same wait don't all come back together.
func (s *UsageSchedule) Block(id string, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.slotLocked(id)
	if next := until.Add(s.between(0, usageBlockJitter)); next.After(sl.next) {
		sl.next = next
	}
}

// Soonest returns the earliest next poll among ids, and false when ids is empty.
func (s *UsageSchedule) Soonest(ids []string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var at time.Time
	for i, id := range ids {
		if n := s.slotLocked(id).next; i == 0 || n.Before(at) {
			at = n
		}
	}
	return at, len(ids) > 0
}

// Forget drops the schedule of accounts not in keep.
func (s *UsageSchedule) Forget(keep map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.slots {
		if !keep[id] {
			delete(s.slots, id)
		}
	}
}

// savedSlot is one account's schedule as persisted.
type savedSlot struct {
	Last time.Time `json:"last,omitzero"`
	Next time.Time `json:"next,omitzero"`
}

// snapshot returns every account's schedule (for persistence).
func (s *UsageSchedule) snapshot() map[string]savedSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]savedSlot, len(s.slots))
	for id, sl := range s.slots {
		out[id] = savedSlot{Last: sl.last, Next: sl.next}
	}
	return out
}

// restore sets an account's schedule from what an earlier run saved. A next time
// further away than the longest interval (a clock change) is clamped.
func (s *UsageSchedule) restore(id string, v savedSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sl := &usageSlot{last: v.Last, next: v.Next}
	if sl.last.After(now) {
		sl.last = now
	}
	if limit := now.Add(UsageIdleMax + usageBlockJitter); sl.next.After(limit) {
		sl.next = limit
	}
	if sl.next.IsZero() {
		sl.next = now
	}
	s.slots[id] = sl
}

// --- probe context ------------------------------------------------------------------------

type usageWantedKey struct{}

// WithUsageWanted marks a probe's context with whether it should read the account's
// usage (a poll) or reuse the last reading (a login and model check between polls).
func WithUsageWanted(ctx context.Context, wanted bool) context.Context {
	return context.WithValue(ctx, usageWantedKey{}, wanted)
}

// UsageWanted reports whether a probe should read usage: true unless the context says
// otherwise (a direct Probe call always reads it).
func UsageWanted(ctx context.Context) bool {
	if v, ok := ctx.Value(usageWantedKey{}).(bool); ok {
		return v
	}
	return true
}

// usageWantedSet is UsageWanted, and whether the context says at all.
func usageWantedSet(ctx context.Context) (wanted, set bool) {
	wanted, set = ctx.Value(usageWantedKey{}).(bool)
	return wanted, set
}
