package observe

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
)

// agentProc is a running agent CLI: the top process of its tree.
type agentProc struct {
	pid       int
	cwd       string
	open      []string // files it holds open, where the OS lists them cheaply
	ancestors []int
	start     time.Time // zero where the process table doesn't carry it
	// server marks a process serving another program (Syre's own chats: codex
	// app-server, grok agent stdio): never matched to a session by cwd.
	server bool
}

// procFinder finds an agent's running processes, for agents that publish no live
// status of their own: the process holding a session's files tells that the session
// is alive and which process it is.
type procFinder struct {
	procs     CodexProcs
	cwd       func(pid int) string
	openFiles func(pid int) []string
	ttl       time.Duration // 0: procTableTTL; negative: list on every call
	isAgent   func(name string) bool
	// isAgentArgv, when set, replaces isAgent for agents whose process name alone can't
	// tell (grok runs as its downloaded binary's name): argv is read only then.
	isAgentArgv func(name string, argv func() []string) bool
	isServer    func(argv []string) bool

	mu   sync.Mutex
	list []agentProc
	at   time.Time
}

// running lists the agent's processes: the cached list while fresh.
func (f *procFinder) running() []agentProc {
	if f.procs == nil {
		return nil
	}
	ttl := f.ttl
	if ttl == 0 {
		ttl = procTableTTL
	}
	f.mu.Lock()
	if ttl > 0 && f.at.After(time.Now().Add(-ttl)) {
		list := f.list
		f.mu.Unlock()
		return list
	}
	f.mu.Unlock()
	snap, err := f.procs.Snapshot()
	if err != nil {
		return nil
	}
	byPID := make(map[int]shells.Proc, len(snap))
	for _, p := range snap {
		byPID[p.PID] = p
	}
	var out []agentProc
	is := func(p shells.Proc) bool {
		if f.isAgentArgv != nil {
			return f.isAgentArgv(p.Name, func() []string { return f.procs.Argv(p.PID) })
		}
		return f.isAgent(p.Name)
	}
	for _, p := range snap {
		if p.Zombie || !is(p) {
			continue
		}
		if parent, ok := byPID[p.PPID]; ok && is(parent) {
			continue // a helper of the agent (its sandbox): the top process holds the session
		}
		ap := agentProc{pid: p.PID, ancestors: ancestors(byPID, p.PID), start: p.Start}
		if f.cwd != nil {
			ap.cwd = f.cwd(p.PID)
		}
		if f.openFiles != nil {
			ap.open = f.openFiles(p.PID)
		}
		if f.isServer != nil {
			ap.server = f.isServer(f.procs.Argv(p.PID))
		}
		out = append(out, ap)
	}
	f.mu.Lock()
	f.list, f.at = out, time.Now()
	f.mu.Unlock()
	return out
}

// expire drops the cached list: the next running() lists the processes again.
func (f *procFinder) expire() {
	f.mu.Lock()
	f.at = time.Time{}
	f.mu.Unlock()
}

// holder is the process holding a file of the session open (holds reports one), else,
// where open files aren't listed, the only interactive agent process in cwd; nil when
// none or ambiguous.
func (f *procFinder) holder(list []agentProc, holds func(file string) bool, cwd string) *agentProc {
	if f.openFiles != nil {
		for i := range list {
			for _, file := range list[i].open {
				if holds(file) {
					return &list[i]
				}
			}
		}
		return nil
	}
	if cwd == "" {
		return nil
	}
	var found *agentProc
	for i := range list {
		p := &list[i]
		if p.server || p.cwd == "" || !samePath(p.cwd, cwd) {
			continue
		}
		if found != nil {
			return nil // two in one dir: which session is whose is unknown
		}
		found = p
	}
	return found
}

// needsCwd reports whether holder may match a session in list by its cwd: without open
// files it does, when some agent process (not a server) reports one. When it does not,
// a session's cwd (read from its file's head) cannot change who holds it.
func (f *procFinder) needsCwd(list []agentProc) bool {
	return f.openFiles == nil && hasCwdProc(list)
}

// hasCwdProc reports whether some agent process in list (not a server) reports its cwd:
// only those can hold a session by cwd.
func hasCwdProc(list []agentProc) bool {
	for i := range list {
		if !list[i].server && list[i].cwd != "" {
			return true
		}
	}
	return false
}

// samePath reports whether two directories are the same, also through symlinks: a
// process reports its cwd resolved (macOS /private/var/tmp/x) while an agent may record
// the path it was given (/var/tmp/x).
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}
