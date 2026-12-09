package observe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Run timing that isn't configurable.
const (
	// watchDebounce gathers a burst of changes into one discovery, and watchMinGap
	// spaces the discoveries of a source whose store keeps changing (an agent at work).
	watchDebounce = 100 * time.Millisecond
	watchMinGap   = time.Second
	// watchFollowUp is the gap allowed instead after a quiet spell: an agent starting a
	// session writes a status file and then the transcript a moment later, and the
	// second change shouldn't wait out the full gap.
	watchFollowUp = 250 * time.Millisecond
	// recentHot keeps a session written this recently in its own file watch, where a
	// directory watch doesn't report appends (macOS).
	recentHot = 10 * time.Minute
)

// Run discovers and reports sessions until ctx ends: once at start, then for each
// source whenever its watched store changes (Watched), when a live session's process
// exits, and every SlowInterval as a safety net. A source that can't be watched, and
// one with a live session whose process is unknown (nothing would report its end), is
// polled every PollInterval; without any watcher every source is. An idle tick does
// nothing: no listing, no process scan.
//
// around wraps each pass (the daemon serialises passes with its other discovery and
// follows each with its own work); when it returns true, passes keep coming every
// PollInterval (a transcript being viewed live). nil runs passes bare.
func (r *Registry) Run(ctx context.Context, around func(pass func()) bool) {
	if around == nil {
		around = func(pass func()) bool { pass(); return false }
	}
	defer func() { r.offsets.flush(r.cfg.Now(), true) }()
	rs := &runState{r: r, watched: map[string]watchEntry{}, unwatched: map[string]bool{},
		dirty: map[string]time.Time{}, resync: map[string]bool{}, last: map[string]time.Time{}, prev: map[string]time.Time{},
		files: map[string]bool{}, goneSeen: map[int]bool{}}
	if !r.cfg.NoWatch {
		if w, err := r.cfg.newWatcher(); err != nil {
			r.cfg.Logger.Info("observe: no file watcher, polling the agents' stores", "err", err)
		} else {
			rs.w = w
			defer func() {
				if rs.w != nil {
					_ = rs.w.Close()
				}
			}()
		}
	}
	rs.syncWatches(nil)
	rs.run(ctx, nil, around)

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		now := r.cfg.Now()
		timer.Reset(max(rs.next().Sub(now), time.Millisecond))
		var events <-chan string
		var errs <-chan error
		if rs.w != nil {
			events, errs = rs.w.Events(), rs.w.Errors()
		}
		select {
		case <-ctx.Done():
			return
		case p, ok := <-events:
			if !ok {
				r.cfg.Logger.Info("observe: the file watcher stopped, polling the agents' stores")
				rs.dropWatcher()
				continue
			}
			rs.note(p, r.cfg.Now())
			continue
		case err := <-errs:
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				// Changes were lost: look at everything.
				rs.lastFull = time.Time{}
			} else if err != nil {
				r.cfg.Logger.Debug("observe: file watcher", "err", err)
			}
			continue
		case <-timer.C:
		}
		now = r.cfg.Now()
		if only, ok := rs.due(now); ok {
			rs.run(ctx, only, around)
		}
	}
}

// watchEntry is a watched directory: whose store it is and how deep in it.
type watchEntry struct {
	agent      string
	depth, max int // depth -1: the parent of a store not created yet
	files      bool
}

// runState is Run's bookkeeping; only Run's goroutine touches it.
type runState struct {
	r         *Registry
	w         dirWatcher
	watched   map[string]watchEntry
	unwatched map[string]bool      // sources polled: not Watched, or too large to watch
	dirty     map[string]time.Time // a change seen since the source's last discovery
	resync    map[string]bool      // its directory set may have changed
	last      map[string]time.Time // the source's last discovery
	prev      map[string]time.Time // and the one before
	lastFull  time.Time
	lastPass  time.Time
	lastCheck time.Time
	keepHot   bool
	files     map[string]bool // files watched on their own (macOS)
	goneSeen  map[int]bool    // exited processes already acted on
}

func (rs *runState) dropWatcher() {
	if rs.w != nil {
		_ = rs.w.Close()
	}
	rs.w = nil
	rs.watched, rs.files = map[string]watchEntry{}, map[string]bool{}
}

// syncWatches brings the watched directories of the sources in only (nil: all) up to
// date with their stores.
func (rs *runState) syncWatches(only map[string]bool) {
	for _, src := range rs.r.cfg.Sources {
		agent := src.Agent()
		if only != nil && !only[agent] {
			continue
		}
		delete(rs.resync, agent)
		ws, ok := src.(Watched)
		if !ok || rs.w == nil {
			rs.unwatched[agent] = true
			continue
		}
		want := map[string]watchEntry{}
		fits := true
		for _, spec := range ws.WatchDirs() {
			tree, ok := watchTree(spec.Path, spec.Depth, maxWatchDirs-len(want))
			if !ok {
				fits = false
				break
			}
			if tree == nil {
				// Not created yet: watch its parent until it is.
				if parent := filepath.Dir(filepath.Clean(spec.Path)); isDir(parent) {
					want[parent] = watchEntry{agent: agent, depth: -1, max: spec.Depth}
				}
				continue
			}
			for dir, d := range tree {
				want[dir] = watchEntry{agent: agent, depth: d, max: spec.Depth, files: spec.Files && d == spec.Depth}
			}
		}
		for dir, e := range rs.watched {
			if e.agent == agent && (!fits || want[dir] != e) {
				rs.w.Remove(dir)
				delete(rs.watched, dir)
			}
		}
		if !fits {
			rs.r.cfg.Logger.Info("observe: store too large to watch, polling it", "agent", agent)
			rs.unwatched[agent] = true
			continue
		}
		rs.unwatched[agent] = false
		for dir, e := range want {
			if err := rs.w.AddDir(dir, e.files); err != nil {
				if e.depth <= 0 {
					rs.unwatched[agent] = true // its store can't be watched: poll it
				}
				continue
			}
			rs.watched[dir] = e
		}
	}
}

// note records a change at path.
func (rs *runState) note(path string, now time.Time) {
	e, ok := rs.watched[path]
	if !ok {
		e, ok = rs.watched[filepath.Dir(path)]
	}
	if !ok {
		return
	}
	if _, seen := rs.dirty[e.agent]; !seen {
		rs.dirty[e.agent] = now
	}
	if e.depth < e.max {
		rs.resync[e.agent] = true // a directory may have appeared
	}
}

// liveInfo is what scheduling needs of a tracked session.
type liveInfo struct {
	agent, path string
	pid         int
	live, hot   bool
}

func (rs *runState) sessions(now time.Time) []liveInfo {
	r := rs.r
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]liveInfo, 0, len(r.sessions))
	for _, t := range r.sessions {
		if t.managed {
			continue
		}
		live := t.s.Live()
		out = append(out, liveInfo{agent: t.s.Agent, path: t.s.Path, pid: t.s.PID, live: live,
			hot: live || now.Sub(t.s.ModTime) < recentHot})
	}
	return out
}

// next is when Run should look again at the latest.
func (rs *runState) next() time.Time {
	cfg := rs.r.cfg
	full := cfg.SlowInterval
	if rs.w == nil {
		full = cfg.PollInterval
	}
	at := rs.lastFull.Add(full)
	earlier := func(t time.Time) {
		if t.Before(at) {
			at = t
		}
	}
	for agent, unw := range rs.unwatched {
		if unw {
			earlier(rs.last[agent].Add(cfg.PollInterval))
		}
	}
	for agent, t := range rs.dirty {
		earlier(maxTime(t.Add(watchDebounce), rs.nextEvent(agent)))
	}
	if rs.keepHot {
		earlier(rs.lastPass.Add(cfg.PollInterval))
	}
	// Run asks after every watcher event: read the sessions in place, no copy.
	rs.r.mu.Lock()
	defer rs.r.mu.Unlock()
	if !rs.r.graceAt.IsZero() {
		earlier(rs.r.graceAt)
	}
	for agent := range rs.r.more {
		earlier(rs.last[agent].Add(watchMinGap))
	}
	for _, t := range rs.r.sessions {
		if t.managed || !t.s.Live() {
			continue
		}
		if t.s.PID > 0 {
			earlier(rs.lastCheck.Add(cfg.CheckInterval))
		} else {
			earlier(rs.last[t.s.Agent].Add(cfg.PollInterval))
		}
	}
	return at
}

// due says which sources to discover now (nil: all), and whether a pass is due at all.
func (rs *runState) due(now time.Time) (map[string]bool, bool) {
	cfg := rs.r.cfg
	full := cfg.SlowInterval
	if rs.w == nil {
		full = cfg.PollInterval
	}
	if !now.Before(rs.lastFull.Add(full)) {
		return nil, true
	}
	only := map[string]bool{}
	pass := false
	for agent, unw := range rs.unwatched {
		if unw && !now.Before(rs.last[agent].Add(cfg.PollInterval)) {
			only[agent] = true
		}
	}
	for agent, t := range rs.dirty {
		if !now.Before(t.Add(watchDebounce)) && !now.Before(rs.nextEvent(agent)) {
			only[agent] = true
		}
	}
	rs.r.mu.Lock()
	if !rs.r.graceAt.IsZero() && !now.Before(rs.r.graceAt) {
		pass = true
	}
	for agent := range rs.r.more {
		if !now.Before(rs.last[agent].Add(watchMinGap)) {
			only[agent] = true
		}
	}
	rs.r.mu.Unlock()
	if rs.keepHot && !now.Before(rs.lastPass.Add(cfg.PollInterval)) {
		pass = true
	}
	check := !now.Before(rs.lastCheck.Add(cfg.CheckInterval))
	if check {
		rs.lastCheck = now
	}
	for _, s := range rs.sessions(now) {
		if !s.live {
			continue
		}
		if s.pid <= 0 {
			if !now.Before(rs.last[s.agent].Add(cfg.PollInterval)) {
				only[s.agent] = true
			}
			continue
		}
		if check && !rs.goneSeen[s.pid] && cfg.gone(s.pid) {
			// Its process exited: drop the source's process cache so this discovery
			// sees it, rather than when the cache expires.
			rs.goneSeen[s.pid] = true
			if pe, ok := rs.r.source(s.agent).(ProcExpirer); ok {
				pe.ExpireProcs()
			}
			only[s.agent] = true
		}
	}
	return only, pass || len(only) > 0
}

// run makes one pass: syncs watches that may be stale, discovers the sources in only
// (nil: all) and reads what changed, inside around.
func (rs *runState) run(ctx context.Context, only map[string]bool, around func(pass func()) bool) {
	now := rs.r.cfg.Now()
	if only == nil {
		rs.syncWatches(nil)
		rs.lastFull = now
		if len(rs.goneSeen) > 0 {
			clear(rs.goneSeen) // pids get reused
		}
	} else if len(rs.resync) > 0 {
		sync := map[string]bool{}
		for agent := range rs.resync {
			if only[agent] {
				sync[agent] = true
			}
		}
		if len(sync) > 0 {
			rs.syncWatches(sync)
		}
	}
	for _, src := range rs.r.cfg.Sources {
		agent := src.Agent()
		if only == nil || only[agent] {
			rs.prev[agent], rs.last[agent] = rs.last[agent], now
			delete(rs.dirty, agent)
		}
	}
	rs.keepHot = around(func() { rs.r.poll(ctx, only) })
	rs.lastPass = now
	rs.watchHotFiles(now)
}

// watchHotFiles keeps a file watch on the transcripts of hot sessions (live, or written
// within recentHot), where directory watches don't report appends (macOS).
func (rs *runState) watchHotFiles(now time.Time) {
	if rs.w == nil {
		return
	}
	want := map[string]bool{}
	for _, s := range rs.sessions(now) {
		if !s.hot || s.path == "" {
			continue
		}
		want[s.path] = true
		if _, err := os.Stat(s.path + "-wal"); err == nil {
			want[s.path+"-wal"] = true // a SQLite store (grok 2.0, agy) grows its WAL
		}
	}
	for p := range rs.files {
		if !want[p] {
			rs.w.Remove(p)
			delete(rs.files, p)
		}
	}
	for p := range want {
		if !rs.files[p] {
			if rs.w.WatchFile(p) == nil {
				rs.files[p] = true
			}
		}
	}
}

// nextEvent is the earliest a change may discover agent again: watchMinGap after its
// last discovery, or watchFollowUp when the one before that was a quiet spell earlier.
func (rs *runState) nextEvent(agent string) time.Time {
	last, prev := rs.last[agent], rs.prev[agent]
	if last.Sub(prev) >= 2*watchMinGap {
		return last.Add(watchFollowUp)
	}
	return last.Add(watchMinGap)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
