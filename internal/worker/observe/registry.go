package observe

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// Registry defaults.
const (
	// DefaultPollInterval is how often a source is discovered again while it can't be
	// watched (no watcher, or one that failed), and while it has a live session whose end
	// nothing reports (one without a known process).
	DefaultPollInterval = 2 * time.Second
	// DefaultSlowInterval is the safety net with watchers: every source is discovered
	// again this often whatever they report.
	DefaultSlowInterval = 20 * time.Second
	// DefaultCheckInterval is how often live sessions' processes are checked (kill(pid,
	// 0) or OpenProcess each, no process listing): an exit is seen within it.
	DefaultCheckInterval = time.Second
	// DefaultGrace holds back a new session that might be Syre's own, so the chat manager
	// or a hook can mark it managed first (a managed chat's session file appears before
	// its session_ready reaches the daemon's bookkeeping). A session whose process and
	// parents are known needs none (Managed tells at once), nor does any while Syre runs
	// no agent (Config.MayManage).
	DefaultGrace = 1500 * time.Millisecond
	// DefaultLookback is how far back the first discovery after start looks: sessions
	// idle for longer are history, not activity.
	DefaultLookback = 24 * time.Hour
)

// Config sets up a Registry.
type Config struct {
	Sources []Source
	// Managed reports a session Syre runs itself (a chat's agent session id, a hook from
	// inside a managed task, a managed process). Such sessions are never reported.
	Managed func(Session) bool
	// MayManage reports whether Syre runs an agent of its own now (a chat or a task).
	// While it runs none, a new session can't be one of its own and none is held back.
	// nil: it may.
	MayManage func() bool
	// Probing reports whether Syre runs a probe of agent's CLI now (a usage, status or
	// model check), and ProbedAt whether one ran at t. A probe can leave a session of its
	// own that nothing ties to its process or its scratch dir (agy's ACP probe: no
	// workspace, and the process is gone): a new session with neither a process nor a
	// cwd waits while its agent is probed, and one first seen during a probe is the
	// probe's. nil: never.
	Probing  func(agent string) bool
	ProbedAt func(agent string, t time.Time) bool
	// Emit receives updates, in order per session.
	Emit func(Update)
	// OffsetsPath is where read offsets persist ("" keeps them in memory only).
	OffsetsPath string

	// PollInterval, SlowInterval and CheckInterval override the defaults above.
	PollInterval, SlowInterval, CheckInterval time.Duration
	// NoWatch makes Run poll every source every PollInterval, as without watchers.
	NoWatch bool
	// Grace is how long a new session that might be managed waits before its first
	// report (0: DefaultGrace; negative: none).
	Grace    time.Duration
	Lookback time.Duration
	Now      func() time.Time
	Logger   *slog.Logger

	// newWatcher and gone replace the OS watcher and the process check (tests).
	newWatcher func() (dirWatcher, error)
	gone       func(pid int) bool
}

// Registry discovers the sources' sessions and reports them incrementally.
type Registry struct {
	cfg     Config
	offsets *offsetStore

	mu       sync.Mutex
	sessions map[string]*tracked
	since    map[string]time.Time // discovery watermark, by agent
	// graceAt is the earliest end of a grace still running (zero: none), and more lists
	// the agents with a read cut short at its limit: Run polls them again soon.
	graceAt time.Time
	more    map[string]bool
}

type tracked struct {
	s         Session
	firstSeen time.Time
	offset    int64
	readSize  int64 // the size and mtime when last read
	readMod   time.Time
	// status and waiting are the live status last reported.
	status      protocol.ChatStatus
	waiting     string
	pending     *protocol.ObservedPendingCall
	alive       bool
	cwd         string // the cwd last reported: one learnt later is reported too
	title       string // the sidecar title last reported: one learnt later is reported too
	continuedIn string // the continuation target last reported from the agent's PID file
	reported    bool
	managed     bool
	// carried marks a session an earlier run read (its offset persisted): its first
	// report in this run is flagged Carried.
	carried bool
}

// New returns a registry; offsets persisted by an earlier run are loaded.
func New(cfg Config) *Registry {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.SlowInterval <= 0 {
		cfg.SlowInterval = DefaultSlowInterval
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = DefaultCheckInterval
	}
	if cfg.Grace < 0 {
		cfg.Grace = 0
	} else if cfg.Grace == 0 {
		cfg.Grace = DefaultGrace
	}
	if cfg.Lookback <= 0 {
		cfg.Lookback = DefaultLookback
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Managed == nil {
		cfg.Managed = func(Session) bool { return false }
	}
	if cfg.newWatcher == nil {
		cfg.newWatcher = newDirWatcher
	}
	if cfg.gone == nil {
		cfg.gone = pidGone
	}
	r := &Registry{cfg: cfg, sessions: map[string]*tracked{}, since: map[string]time.Time{}, more: map[string]bool{}}
	r.offsets = loadOffsets(cfg.OffsetsPath, cfg.Logger)
	return r
}

// discoverySlack re-lists a little before the watermark: a transcript written in the
// same instant as the last discovery is not missed.
const discoverySlack = 2 * time.Second

// Poll discovers every source once and reads what changed.
func (r *Registry) Poll(ctx context.Context) { r.poll(ctx, nil) }

// poll discovers the sources named in only (nil: all), then reads each tracked session
// that changed and reports what is new.
func (r *Registry) poll(ctx context.Context, only map[string]bool) {
	now := r.cfg.Now()
	for _, src := range r.cfg.Sources {
		agent := src.Agent()
		if only != nil && !only[agent] {
			continue
		}
		r.mu.Lock()
		since, ok := r.since[agent]
		r.mu.Unlock()
		if !ok {
			since = now.Add(-r.cfg.Lookback)
		}
		found, err := src.Discover(ctx, since.Add(-discoverySlack))
		if err != nil {
			r.cfg.Logger.Debug("observe: discover failed", "agent", agent, "err", err)
			continue
		}
		r.mu.Lock()
		r.since[agent] = now
		r.mu.Unlock()
		for _, s := range found {
			r.track(s, now)
		}
	}
	r.mu.Lock()
	r.graceAt = time.Time{}
	clear(r.more)
	list := make([]*tracked, 0, len(r.sessions))
	for _, t := range r.sessions {
		list = append(list, t)
	}
	r.mu.Unlock()

	for _, t := range list {
		r.step(ctx, t, now)
	}
	r.prune(now)
	r.offsets.flush(now, false)
}

// prune forgets sessions whose transcript hasn't changed within the lookback and that
// have no live agent process: they are history now. Their offsets stay, so one that resumes continues where it was.
// A session that never had a transcript (claude's, ended or cleared before its first
// prompt) is forgotten once its end was reported: there is nothing of it to read.
func (r *Registry) prune(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, t := range r.sessions {
		if t.s.Live() {
			continue
		}
		if t.s.Path == "" && t.reported || !t.s.ModTime.IsZero() && now.Sub(t.s.ModTime) > r.cfg.Lookback {
			delete(r.sessions, k)
		}
	}
}

// track records a discovered session (or refreshes what discovery knows about it).
func (r *Registry) track(s Session, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.sessions[s.Key()]; ok {
		t.s = s
		return
	}
	t := &tracked{s: s, firstSeen: now}
	if s.Path != "" {
		if o, ok := r.offsets.get(s.Key()); ok && o.Path == s.Path {
			t.offset = o.Offset
			if s.Size < o.Offset {
				t.offset = 0 // rewritten or truncated: read it again from the start
			}
			// A session read before this run is not new: no grace, it was reported then.
			t.firstSeen = now.Add(-r.cfg.Grace)
			t.carried = true
		}
	}
	r.sessions[s.Key()] = t
}

func (r *Registry) step(ctx context.Context, t *tracked, now time.Time) {
	s := t.s
	if t.managed {
		return
	}
	if r.cfg.Managed(s) {
		t.managed = true
		r.offsets.drop(s.Key())
		if t.reported {
			r.emit(Update{Kind: UpdateRetract, Session: s})
		}
		return
	}
	if !t.reported && !t.carried && s.PID <= 0 && s.Cwd == "" {
		// Nothing ties it to a process or a directory: it may be a probe's own.
		if r.cfg.Probing != nil && r.cfg.Probing(s.Agent) && now.Sub(t.firstSeen) < maxProbeHold {
			r.wakeAt(now.Add(probeRecheck))
			return
		}
		if r.cfg.ProbedAt != nil && r.cfg.ProbedAt(s.Agent, t.firstSeen) {
			return // looked at again when it changes: a cwd or process learnt later tells
		}
	}
	if !t.reported && now.Sub(t.firstSeen) < r.cfg.Grace && r.mayBeManaged(s) {
		// Give the managed markers time to arrive; Run looks again when the grace ends.
		r.wakeAt(t.firstSeen.Add(r.cfg.Grace))
		return
	}
	statusChanged := s.Status != t.status || s.Waiting != t.waiting || !s.Pending.Equal(t.pending) || s.Alive != t.alive ||
		s.Cwd != "" && s.Cwd != t.cwd || s.Title != "" && s.Title != t.title ||
		s.ContinuedIn != "" && s.ContinuedIn != t.continuedIn
	fileChanged := s.Size != t.readSize || !s.ModTime.Equal(t.readMod)
	if t.reported && !fileChanged && !statusChanged {
		return // unchanged since the last read
	}
	var evs []protocol.AgentChatEvent
	if !t.reported || fileChanged {
		if s.Size < t.offset {
			t.offset = 0
		}
		var next int64
		var err error
		evs, next, err = r.source(s.Agent).Read(ctx, s, t.offset)
		if err != nil {
			r.cfg.Logger.Debug("observe: read failed", "session", s.Key(), "err", err)
			return
		}
		// Every agent's artifacts show, whatever its source extracts itself.
		for i := range evs {
			if evs[i].Kind == protocol.EventToolCall {
				evs[i].ToolCall = chat.AddToolLinks(evs[i].ToolCall)
			}
		}
		// Only a read that reached the end counts as caught up; a capped read goes again.
		if next >= s.Size {
			t.readSize, t.readMod = s.Size, s.ModTime
		} else if next > t.offset {
			r.mu.Lock()
			r.more[s.Agent] = true
			r.mu.Unlock()
		}
		if next != t.offset {
			t.offset = next
			if s.Path != "" {
				r.offsets.set(s.Key(), offsetRec{Path: s.Path, Offset: next})
			}
		}
	}
	if len(evs) > 0 || !t.reported || statusChanged {
		carried := t.carried && !t.reported
		t.reported = true
		t.status, t.waiting, t.pending, t.alive = s.Status, s.Waiting, s.Pending, s.Alive
		if s.Cwd != "" {
			t.cwd = s.Cwd
		}
		if s.Title != "" {
			t.title = s.Title
		}
		if s.ContinuedIn != "" {
			t.continuedIn = s.ContinuedIn
		}
		r.emit(Update{Kind: UpdateEvents, Session: s, Events: evs, Carried: carried})
	}
}

// Probe holds: a session that may be a probe's own waits at most maxProbeHold for the
// probe to end, looked at every probeRecheck.
const (
	maxProbeHold = 90 * time.Second
	probeRecheck = 500 * time.Millisecond
)

// wakeAt makes Run look at the held sessions again by at.
func (r *Registry) wakeAt(at time.Time) {
	r.mu.Lock()
	if r.graceAt.IsZero() || at.Before(r.graceAt) {
		r.graceAt = at
	}
	r.mu.Unlock()
}

// mayBeManaged reports whether s might still turn out to be Syre's own: Syre runs agents
// now, and s's process or its parents are unknown (when known, Managed has decided).
func (r *Registry) mayBeManaged(s Session) bool {
	if r.cfg.MayManage != nil && !r.cfg.MayManage() {
		return false
	}
	return s.PID <= 0 || len(s.Ancestors) == 0
}

func (r *Registry) source(agent string) Source {
	for _, src := range r.cfg.Sources {
		if src.Agent() == agent {
			return src
		}
	}
	return nil
}

func (r *Registry) emit(u Update) {
	if r.cfg.Emit != nil {
		r.cfg.Emit(u)
	}
}

// Sessions lists the sessions reported so far and not retracted.
func (r *Registry) Sessions() []Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Session
	for _, t := range r.sessions {
		if t.reported && !t.managed {
			out = append(out, t.s)
		}
	}
	return out
}
