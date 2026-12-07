package activity

import (
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// Publisher defaults.
const (
	// DefaultDebounce: a speaking state must hold this long before it is published, so a
	// brief buffered burst right before turn_end doesn't flash "outputting".
	DefaultDebounce = 300 * time.Millisecond
	// DefaultMinInterval is the shortest gap between two publishes of one session (at most
	// ~3 per second, whatever the engine streams).
	DefaultMinInterval = 300 * time.Millisecond
	// DefaultMaxWait bounds how long a debounced change can be held back by a stream of
	// further changes (a stream of deltas still shows up about once a second).
	DefaultMaxWait = time.Second
	// DefaultRateInterval is the shortest gap between publishes that only update the
	// output rate (tokens/s) while speaking.
	DefaultRateInterval = time.Second
	// DefaultWorkingDwell is the minimum time a published working state is held before
	// relaxing back to thinking, so fast tools (<100 ms) are visible without flickering
	// between working and thinking.
	DefaultWorkingDwell = 1500 * time.Millisecond
	// DefaultSpeakingQuiet is how long speaking may go without a new delta before decaying
	// back to thinking (e.g. when a model pauses to generate tool-call JSON).
	DefaultSpeakingQuiet = 1500 * time.Millisecond
)

// PublisherOptions configures a Publisher. Zero values take the defaults.
type PublisherOptions struct {
	Debounce      time.Duration
	MinInterval   time.Duration
	MaxWait       time.Duration
	RateInterval  time.Duration
	WorkingDwell  time.Duration
	SpeakingQuiet time.Duration
	// Now and AfterFunc are the clock and timer (tests replace them).
	Now       func() time.Time
	AfterFunc func(d time.Duration, f func()) Timer
	// Describe tells a nested agent process's conversation, for its node (nil: none).
	Describe func(ownership.ProcRef) (ownership.AgentInfo, bool)
	// Overdue is told once of nodes held back past ownership.HoldFor for want of their
	// parent (nil: nothing).
	Overdue func(key string, nodes []protocol.ActivityNode)
}

// Timer is the part of *time.Timer the publisher uses.
type Timer interface{ Stop() bool }

// Publisher sends session activity to the hub at a bounded rate per session: changes to
// the state, tool or label are debounced (no flapping faster than Debounce) and spaced at
// least MinInterval apart; rate-only updates at most every RateInterval. The latest
// activity always wins: a held-back change is replaced, never queued, and is sent when its
// timer fires. Safe for concurrent use; send is called without the publisher's lock held.
type Publisher struct {
	opts PublisherOptions
	send func(protocol.SessionActivity)

	mu      sync.Mutex
	entries map[string]*pubEntry
	held    ownership.Holdback
}

type pubEntry struct {
	procs Procs // latest processes from the process poller
	// reported are the nodes the session's own activity reported and calls its shell
	// calls in flight (before merging with the processes), kept so a processes-only
	// update merges them again.
	reported       []protocol.ActivityNode
	calls          []ownership.Call
	sent           protocol.SessionActivity // last published
	sentAt         time.Time
	hasSent        bool
	workingUntil   time.Time                 // earliest time a published working state may relax to thinking
	lastSpeakingAt time.Time                 // when the latest speaking Update arrived
	pending        *protocol.SessionActivity // latest unpublished activity
	firstAt        time.Time                 // when the oldest unpublished change arrived
	timer          Timer
	timerAt        time.Time
	quietTimer     Timer
	forgotten      bool
}

// NewPublisher returns a publisher that hands activities to send.
func NewPublisher(opts PublisherOptions, send func(protocol.SessionActivity)) *Publisher {
	if opts.Debounce <= 0 {
		opts.Debounce = DefaultDebounce
	}
	if opts.MinInterval <= 0 {
		opts.MinInterval = DefaultMinInterval
	}
	if opts.MaxWait <= 0 {
		opts.MaxWait = DefaultMaxWait
	}
	if opts.RateInterval <= 0 {
		opts.RateInterval = DefaultRateInterval
	}
	if opts.WorkingDwell <= 0 {
		opts.WorkingDwell = DefaultWorkingDwell
	}
	if opts.SpeakingQuiet <= 0 {
		opts.SpeakingQuiet = DefaultSpeakingQuiet
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.AfterFunc == nil {
		opts.AfterFunc = func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
	}
	return &Publisher{opts: opts, send: send, entries: map[string]*pubEntry{}}
}

// transient states are debounced; the others (a human is needed, the turn ended, it
// can't run) are published as soon as the minimum interval allows.
func transient(state protocol.ActivityState) bool {
	switch state {
	case protocol.ActivityThinking, protocol.ActivityWorking, protocol.ActivitySpeaking:
		return true
	case protocol.ActivityAsking, protocol.ActivityBlocked, protocol.ActivityQueued, protocol.ActivityDone,
		protocol.ActivityError:
	}
	return false
}

func sameView(a, b protocol.SessionActivity) bool {
	return a.State == b.State && a.Tool == b.Tool && a.Label == b.Label && a.Settlement == b.Settlement && a.Coarse == b.Coarse
}

// tree sets a's nodes: what the session reported merged with its processes
// (ownership.Build). A node whose parent isn't there yet is held back; one held past
// ownership.HoldFor goes to the Overdue hook once (an error: it is never shown at the
// top).
func (p *Publisher) tree(key string, e *pubEntry, a *protocol.SessionActivity, now time.Time) {
	nodes, held := Tree(e.reported, e.calls, e.procs, p.opts.Describe)
	a.Nodes = nodes
	if len(a.Nodes) == 0 {
		a.Nodes = nil
	}
	if overdue := p.held.Note(key, held, now); len(overdue) > 0 && p.opts.Overdue != nil {
		p.opts.Overdue(key, overdue)
	}
}

// SetProcs records the processes of session key (from the process poller) and
// publishes its latest activity with them, under the same limits as any other change (a
// tree change is debounced like a transient state: out within ~1 s). A session with no
// activity yet keeps the processes for its first one.
func (p *Publisher) SetProcs(key string, procs Procs) {
	p.mu.Lock()
	e := p.entries[key]
	if e == nil {
		if len(procs) == 0 {
			p.mu.Unlock()
			return
		}
		e = &pubEntry{}
		p.entries[key] = e
	}
	e.procs = procs
	var a protocol.SessionActivity
	switch {
	case e.pending != nil:
		a = *e.pending
	case e.hasSent:
		a = e.sent
	default:
		p.mu.Unlock()
		return
	}
	now := p.opts.Now()
	a.At = now.UTC()
	out, ok := p.updateLocked(key, e, a, now)
	p.mu.Unlock()
	if ok {
		p.send(out)
	}
}

// Update records the session's latest activity and publishes it now or later. Its tree
// is the nodes it reported merged with its processes (SetProcs).
func (p *Publisher) Update(a protocol.SessionActivity) { p.UpdateWith(a, nil) }

// UpdateWith is Update for a session that also says which shell calls it has in flight
// (activity.Chat.Calls): the shell running one nests under its caller.
func (p *Publisher) UpdateWith(a protocol.SessionActivity, calls []ownership.Call) {
	if a.State == "" || (a.ChatID == "" && a.TaskID == "") {
		return
	}
	now := p.opts.Now()
	key := a.Key()
	p.mu.Lock()
	e := p.entries[key]
	if e == nil {
		e = &pubEntry{}
		p.entries[key] = e
	}
	e.reported, e.calls = a.Nodes, calls // as the session reported them, before merging
	out, ok := p.updateLocked(key, e, a, now)
	p.mu.Unlock()
	if ok {
		p.send(out)
	}
}

// updateLocked records a as e's latest activity; it returns the activity to send now,
// if any (sent by the caller after unlocking).
func (p *Publisher) updateLocked(key string, e *pubEntry, a protocol.SessionActivity, now time.Time) (protocol.SessionActivity, bool) {
	p.tree(key, e, &a, now)
	if a.State == protocol.ActivitySpeaking {
		e.lastSpeakingAt = now
		if e.hasSent && e.sent.State == protocol.ActivitySpeaking {
			// Another delta arrived while speaking is shown: push back the quiet-period decay.
			p.armQuietLocked(key, e, p.opts.SpeakingQuiet)
		}
	}
	if e.hasSent && sameView(a, e.sent) && a.SameDetail(e.sent) && a.TokensPerSec == e.sent.TokensPerSec {
		// Back to (or still at) what the hub shows: nothing to publish.
		if e.sent.State == protocol.ActivityWorking && e.pending != nil {
			e.workingUntil = now.Add(p.opts.WorkingDwell)
		}
		e.pending = nil
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
		return protocol.SessionActivity{}, false
	}
	if e.pending == nil {
		e.firstAt = now
	}
	if e.pending != nil && sameView(a, *e.pending) && e.timer != nil {
		// The same state again (a speaking rate update, new shell or sub-agent detail):
		// it is already planned; the debounce measures how long a state holds, not how
		// long the stream is quiet.
		cp := a
		e.pending = &cp
		return protocol.SessionActivity{}, false
	}
	cp := a
	e.pending = &cp

	var at time.Time
	switch {
	case !e.hasSent || (!sameView(a, e.sent) && !transient(a.State)):
		at = e.sentAt.Add(p.opts.MinInterval) // zero sentAt: now
	case a.State == protocol.ActivityWorking && !sameView(a, e.sent):
		// Tool calls publish immediately (subject to MinInterval) so fast tools (<100 ms)
		// are visible; the trailing WorkingDwell holds them calmly before relaxing.
		at = e.sentAt.Add(p.opts.MinInterval)
	case a.State == protocol.ActivityThinking && e.hasSent && e.sent.State == protocol.ActivityWorking:
		// Relaxing from working to thinking waits for the minimum dwell so rapid tools
		// don't flap the ring back and forth.
		at = e.workingUntil
		if min := e.sentAt.Add(p.opts.MinInterval); at.Before(min) {
			at = min
		}
	case !sameView(a, e.sent) || !a.SameDetail(e.sent):
		// Speaking, thinking (other than from working), or shell / sub-agent changes: debounced.
		at = now.Add(p.opts.Debounce)
		if lim := e.firstAt.Add(p.opts.MaxWait); at.After(lim) {
			at = lim
		}
		if min := e.sentAt.Add(p.opts.MinInterval); at.Before(min) {
			at = min
		}
	default: // only the rate changed
		at = e.sentAt.Add(p.opts.RateInterval)
		if e.timer != nil && e.timerAt.Before(at) {
			at = e.timerAt // a sooner publish is already planned
		}
	}
	if !at.After(now) {
		return p.takeLocked(key, e, now), true
	}
	p.scheduleLocked(key, e, at, now)
	return protocol.SessionActivity{}, false
}

// takeLocked marks the pending activity published and returns it.
func (p *Publisher) takeLocked(key string, e *pubEntry, now time.Time) protocol.SessionActivity {
	out := *e.pending
	e.pending = nil
	e.sent, e.sentAt, e.hasSent = out, now, true
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	switch out.State {
	case protocol.ActivityWorking:
		e.workingUntil = now.Add(p.opts.WorkingDwell)
		p.stopQuietLocked(e)
	case protocol.ActivitySpeaking:
		e.workingUntil = time.Time{}
		rem := p.opts.SpeakingQuiet
		if !e.lastSpeakingAt.IsZero() {
			rem = max(0, e.lastSpeakingAt.Add(p.opts.SpeakingQuiet).Sub(now))
		}
		p.armQuietLocked(key, e, rem)
	case protocol.ActivityThinking, protocol.ActivityAsking, protocol.ActivityBlocked, protocol.ActivityQueued,
		protocol.ActivityDone, protocol.ActivityError, "":
		e.workingUntil = time.Time{}
		p.stopQuietLocked(e)
	}
	return out
}

func (p *Publisher) armQuietLocked(key string, e *pubEntry, d time.Duration) {
	if e.quietTimer != nil {
		e.quietTimer.Stop()
	}
	e.quietTimer = p.opts.AfterFunc(d, func() { p.onSpeakingQuiet(key, e) })
}

func (p *Publisher) stopQuietLocked(e *pubEntry) {
	if e.quietTimer != nil {
		e.quietTimer.Stop()
		e.quietTimer = nil
	}
}

func (p *Publisher) onSpeakingQuiet(key string, e *pubEntry) {
	p.mu.Lock()
	if e.forgotten || p.entries[key] != e || !e.hasSent || e.sent.State != protocol.ActivitySpeaking {
		p.mu.Unlock()
		return
	}
	if e.pending != nil && e.pending.State != protocol.ActivitySpeaking {
		p.mu.Unlock()
		return
	}
	now := p.opts.Now()
	decay := e.sent
	decay.State = protocol.ActivityThinking
	decay.Tool = ""
	decay.Label = ""
	decay.TokensPerSec = 0
	decay.Since = now.UTC()
	decay.At = now.UTC()
	p.tree(key, e, &decay, now)
	e.pending = &decay
	out := p.takeLocked(key, e, now)
	p.mu.Unlock()
	p.send(out)
}

func (p *Publisher) scheduleLocked(key string, e *pubEntry, at, now time.Time) {
	if e.timer != nil {
		if e.timerAt.Equal(at) {
			return
		}
		e.timer.Stop()
	}
	e.timerAt = at
	e.timer = p.opts.AfterFunc(at.Sub(now), func() { p.fire(key, e) })
}

func (p *Publisher) fire(key string, e *pubEntry) {
	p.mu.Lock()
	if e.forgotten || p.entries[key] != e || e.pending == nil {
		if e.timer != nil {
			e.timer = nil
		}
		p.mu.Unlock()
		return
	}
	out := p.takeLocked(key, e, p.opts.Now())
	p.mu.Unlock()
	p.send(out)
}

// Flush publishes key's held-back activity now (e.g. the final state of a task that
// ended, before its process is reaped).
func (p *Publisher) Flush(key string) {
	p.mu.Lock()
	e := p.entries[key]
	if e == nil || e.pending == nil {
		p.mu.Unlock()
		return
	}
	out := p.takeLocked(key, e, p.opts.Now())
	p.mu.Unlock()
	p.send(out)
}

// Forget drops a session (its chat was discarded): nothing more is sent for it.
func (p *Publisher) Forget(key string) {
	p.mu.Lock()
	if e := p.entries[key]; e != nil {
		e.forgotten = true
		if e.timer != nil {
			e.timer.Stop()
		}
		p.stopQuietLocked(e)
		delete(p.entries, key)
		p.held.Forget(key)
	}
	p.mu.Unlock()
}

// Snapshot returns the latest activity of every session (published or held back), to
// re-send after a reconnect.
func (p *Publisher) Snapshot() []protocol.SessionActivity {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]protocol.SessionActivity, 0, len(p.entries))
	for _, e := range p.entries {
		switch {
		case e.pending != nil:
			out = append(out, *e.pending)
		case e.hasSent:
			out = append(out, e.sent)
		}
	}
	return out
}

// Nodes returns session key's latest tree (published or held back): the nodes it
// reported merged with its shells (stall handling reads their states).
func (p *Publisher) Nodes(key string) []protocol.ActivityNode {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[key]
	switch {
	case e == nil:
		return nil
	case e.pending != nil:
		return append([]protocol.ActivityNode(nil), e.pending.Nodes...)
	case e.hasSent:
		return append([]protocol.ActivityNode(nil), e.sent.Nodes...)
	}
	return nil
}

// Prune drops sessions whose last activity is terminal and older than age (bounds memory
// on long-running daemons).
func (p *Publisher) Prune(age time.Duration) {
	cut := p.opts.Now().Add(-age)
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.entries {
		if e.pending == nil && e.hasSent && protocol.ActivityTerminal(e.sent.State) && e.sentAt.Before(cut) && len(e.procs) == 0 {
			delete(p.entries, k)
			p.held.Forget(k)
		}
	}
}
