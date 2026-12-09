package auth

import (
	"sync"
	"time"
)

// LoginLimiter throttles repeated failed logins per client key (usually the peer IP)
// with exponential backoff. The first FreeAttempts failures are not delayed; each
// further failure doubles the lockout, starting at BaseDelay and capped at MaxDelay.
// A successful login clears the key.
//
// An attempt is counted from Begin, not from its verdict: attempts still being checked
// use up the free budget too, so parallel guesses cannot all slip in before the first
// failure lands, and once the budget is spent a key has one attempt in flight at a time.
type LoginLimiter struct {
	FreeAttempts int
	BaseDelay    time.Duration
	MaxDelay     time.Duration
	// Now is the clock; tests may replace it.
	Now func() time.Time

	mu      sync.Mutex
	entries map[string]*loginEntry
}

type loginEntry struct {
	failures    int
	inflight    int
	lockedUntil time.Time
	lastSeen    time.Time
}

// staleAfter is how long an idle entry is kept before it is pruned.
const staleAfter = time.Hour

// pruneThreshold is the entry count above which stale entries are swept.
const pruneThreshold = 1024

// NewLoginLimiter returns a limiter allowing 5 free attempts, then backing off from
// 1s up to 5 minutes.
func NewLoginLimiter() *LoginLimiter {
	return &LoginLimiter{
		FreeAttempts: 5,
		BaseDelay:    time.Second,
		MaxDelay:     5 * time.Minute,
		Now:          time.Now,
		entries:      make(map[string]*loginEntry),
	}
}

// LoginAttempt is one login attempt Begin let through. The caller ends it exactly once
// with Fail or Succeed, or with End when it produced no verdict (a malformed request);
// End after Fail or Succeed does nothing, so `defer a.End()` is safe.
type LoginAttempt struct {
	l    *LoginLimiter
	key  string
	done bool
}

// Begin starts a login attempt for key, or returns nil and how long to wait.
func (l *LoginLimiter) Begin(key string) (*LoginAttempt, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	if l.entries == nil {
		l.entries = make(map[string]*loginEntry)
	}
	if len(l.entries) >= pruneThreshold {
		l.pruneLocked(now)
	}
	e := l.entries[key]
	if e == nil {
		e = &loginEntry{}
		l.entries[key] = e
	}
	if wait := e.lockedUntil.Sub(now); wait > 0 {
		return nil, wait
	}
	if e.failures+e.inflight >= l.FreeAttempts && e.inflight > 0 {
		return nil, l.BaseDelay
	}
	e.inflight++
	e.lastSeen = now
	return &LoginAttempt{l: l, key: key}, 0
}

// finish ends the attempt; it reports the key's entry, or nil when already ended.
func (a *LoginAttempt) finish() *loginEntry {
	if a == nil || a.done {
		return nil
	}
	a.done = true
	e := a.l.entries[a.key]
	if e != nil && e.inflight > 0 {
		e.inflight--
	}
	return e
}

// Fail records the attempt as a failed login and returns the resulting lockout (0 if none).
func (a *LoginAttempt) Fail() time.Duration {
	if a == nil {
		return 0
	}
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if a.done {
		return 0
	}
	e := a.finish()
	if e == nil {
		e = &loginEntry{}
		l.entries[a.key] = e
	}
	now := l.Now()
	e.failures++
	e.lastSeen = now
	over := e.failures - l.FreeAttempts
	if over <= 0 {
		return 0
	}
	delay := l.BaseDelay
	for i := 1; i < over && delay < l.MaxDelay; i++ {
		delay *= 2
	}
	delay = min(delay, l.MaxDelay)
	e.lockedUntil = now.Add(delay)
	return delay
}

// Succeed records the attempt as a successful login, which clears the key's failures.
func (a *LoginAttempt) Succeed() {
	if a == nil {
		return
	}
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	if e := a.finish(); e != nil {
		e.failures, e.lockedUntil = 0, time.Time{}
		if e.inflight == 0 {
			delete(a.l.entries, a.key)
		}
	}
}

// End ends an attempt that produced no verdict; after Fail or Succeed it does nothing.
func (a *LoginAttempt) End() {
	if a == nil {
		return
	}
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	a.finish()
}

func (l *LoginLimiter) pruneLocked(now time.Time) {
	for k, e := range l.entries {
		if e.inflight == 0 && now.Sub(e.lastSeen) > staleAfter && now.After(e.lockedUntil) {
			delete(l.entries, k)
		}
	}
}

// WindowLimiter allows at most Limit events per key in each fixed Window (for
// unauthenticated requests that create rows, such as CLI login codes).
type WindowLimiter struct {
	Limit  int
	Window time.Duration
	// Now is the clock; tests may replace it.
	Now func() time.Time

	mu      sync.Mutex
	windows map[string]*window
}

type window struct {
	start time.Time
	count int
}

// NewWindowLimiter returns a limiter allowing limit events per key per window.
func NewWindowLimiter(limit int, per time.Duration) *WindowLimiter {
	return &WindowLimiter{Limit: limit, Window: per, Now: time.Now, windows: make(map[string]*window)}
}

// Allow records an event for key and reports whether it is within the limit.
func (l *WindowLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	if len(l.windows) >= pruneThreshold {
		for k, w := range l.windows {
			if now.Sub(w.start) >= l.Window {
				delete(l.windows, k)
			}
		}
	}
	w := l.windows[key]
	if w == nil || now.Sub(w.start) >= l.Window {
		w = &window{start: now}
		l.windows[key] = w
	}
	if w.count >= l.Limit {
		return false
	}
	w.count++
	return true
}
