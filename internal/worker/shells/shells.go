// Package shells counts the shell processes under each agent session syred hosts
// (chat engines and PTY tasks), from the process tree rather than the agent's event
// stream, so background shells (claude's run_in_background, codex background terminals)
// count for as long as they run, even after the tool call returned and after the session
// ended. One process-table snapshot per tick serves every session. See
// docs/design/activity.md.
package shells

import (
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shellint"
)

// Proc is one process of a snapshot.
type Proc struct {
	PID, PPID int
	// PGID is the process group (0 where the OS has none, Windows).
	PGID int
	// TPGID is the foreground process group of its controlling terminal (0: none or
	// unknown). A shell whose terminal's foreground group isn't its own is running a
	// command in the foreground.
	TPGID int
	// Name is the executable's base name ("zsh", "bash.exe").
	Name string
	// Start is the process start time; zero where the snapshot does not carry it (the
	// source's Details fills it in).
	Start time.Time
	// CPU is the cumulative user + system time, when CPUKnown.
	CPU      time.Duration
	CPUKnown bool
	// IO is the cumulative bytes the process read and wrote, of every kind the OS counts
	// (see the sources: files, pipes and sockets on Linux and Windows, disk only on
	// macOS), when IOKnown.
	IO      uint64
	IOKnown bool
	Zombie  bool
}

// Source reads the process table.
type Source interface {
	// Snapshot lists every process.
	Snapshot() ([]Proc, error)
	// Details fills in what Snapshot leaves out because it is costly for every process
	// (start time and CPU on Windows, I/O everywhere, CPU on macOS). Called only for
	// processes of a session's tree.
	Details(p *Proc)
	// Argv is pid's command line ("" entries where unknown).
	Argv(pid int) []string
}

// Killer signals one process.
type Killer interface {
	// Terminate asks pid to stop (SIGTERM; Windows has no gentle signal and terminates).
	Terminate(pid int) error
	// Kill stops pid at once (SIGKILL / TerminateProcess).
	Kill(pid int) error
}

// busyCPU is the share of the tick a shell tree must spend on the CPU to count busy
// without a child process (a loop in the shell itself).
const busyCPU = 0.05

// cpuWindow and cpuSustained decide when CPU use is progress (shell.cpuAt): the tree was
// on the CPU (busyCPU of the tick) for ticks adding up to cpuSustained of the last
// cpuWindow. One busy tick is not: a loop that polls spends a moment of CPU on every
// probe (gh, kubectl, a script) and has still shown nothing the session can use.
const (
	cpuWindow    = 30 * time.Second
	cpuSustained = cpuWindow / 2
)

// KillGrace is how long killed processes get to exit after Terminate before Kill.
const KillGrace = 2 * time.Second

// Options configures a Tracker. Zero values take the defaults.
type Options struct {
	Source Source
	Killer Killer
	Now    func() time.Time
	// AfterFunc schedules the forced kill after KillGrace (tests replace it).
	AfterFunc func(d time.Duration, f func())
}

// Tracker keeps the shells of every session. Safe for concurrent use.
type Tracker struct {
	opts Options

	mu       sync.Mutex
	sessions map[string]*session
	argv     map[procID]string // cleaned command lines by process
	lastTick time.Time
	// exited are each session's shells whose process ended within exitedKeep (oldest
	// first). They outlive the session's record but never cause a snapshot.
	exited map[string][]ExitedShell
}

type procID struct {
	pid   int
	start int64
}

type session struct {
	root      int
	rootStart time.Time
	shells    map[procID]*shell
	reported  activity.Procs
	hasReport bool
	// own are the agent's own processes at the last tick, by pid (AgentUse); nil until
	// its first tick, or when its process is gone. use is their CPU use at that tick.
	own map[int]ownMark
	use AgentUse
}

// ownMark is one of the agent's own processes at a tick: its start key and CPU time.
type ownMark struct {
	start int64
	cpu   time.Duration
}

// AgentUse is a session's agent's own CPU use at the last tick: the agent process and the
// processes Walk looks through (its helpers), not its shells, servers or nested agents,
// whose work the tree shows on its own.
type AgentUse struct {
	// CPU is the share of one core they used since the previous tick, when Known: the OS
	// reports CPU time for each of them and there was a previous tick to compare with.
	CPU   float64
	Known bool
}

// exitedKeep is how long a shell that exited is remembered (Progress.Exited).
const exitedKeep = 10 * time.Minute

// shell is one process of a session's tree the tracker follows: a shell, a server or a
// nested agent (ownership.Walk).
type shell struct {
	id     procID
	kind   protocol.NodeKind
	agent  string
	orphan bool
	// parent is the node it hangs under (zero: the session's agent).
	parent   procID
	start    time.Time
	cmd      string
	cmdFinal bool // cmd is settled (see command); until then it is re-read each tick
	busy     bool
	since    time.Time
	dangling bool
	cpu      time.Duration // the tree's CPU at the last tick
	cpuKnown bool

	// Stall detection (Progress): the last tick the tree's CPU use was sustained (see
	// cpuSustained) and the last tick it did I/O (its summed I/O grew, or a process
	// joined the tree).
	cpuAt, ioAt time.Time
	cpuTicks    []cpuTick // the ticks of the last cpuWindow, oldest first
	io          uint64    // the tree's summed I/O at the last tick
	ioKnown     bool
	sampled     bool          // io and pids hold a previous tick's values
	pids        map[int]int64 // the tree's processes at the last tick (pid → start key)
}

// New returns a tracker reading the OS process table (or opts.Source).
func New(opts Options) *Tracker {
	if opts.Source == nil {
		opts.Source = OSSource()
	}
	if opts.Killer == nil {
		opts.Killer = OSKiller()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.AfterFunc == nil {
		opts.AfterFunc = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	}
	return &Tracker{opts: opts, sessions: map[string]*session{}, argv: map[procID]string{}, exited: map[string][]ExitedShell{}}
}

// table is one snapshot indexed by pid and parent.
type table struct {
	src    Source
	procs  map[int]*Proc
	kids   map[int][]int
	group  map[int][]int // pgid → members
	filled map[int]bool
}

func newTable(src Source, procs []Proc) *table {
	t := &table{src: src, procs: make(map[int]*Proc, len(procs)), kids: map[int][]int{}, group: map[int][]int{}, filled: map[int]bool{}}
	for i := range procs {
		p := &procs[i]
		if p.PID <= 0 {
			continue
		}
		t.procs[p.PID] = p
	}
	for pid, p := range t.procs {
		if p.PPID != pid && p.PPID > 0 {
			t.kids[p.PPID] = append(t.kids[p.PPID], pid)
		}
		if p.PGID > 0 {
			t.group[p.PGID] = append(t.group[p.PGID], pid)
		}
	}
	for _, k := range t.kids {
		slices.Sort(k)
	}
	return t
}

// get returns pid with its details filled in.
func (t *table) get(pid int) *Proc {
	p := t.procs[pid]
	if p == nil {
		return nil
	}
	if !t.filled[pid] {
		t.filled[pid] = true
		if p.Start.IsZero() || !p.CPUKnown || !p.IOKnown {
			t.src.Details(p)
		}
	}
	return p
}

// children returns pid's live children. A child that started before its parent is a
// stale parent link (the parent's pid was reused, Windows) and is skipped.
func (t *table) children(pid int) []*Proc {
	parent := t.get(pid)
	var out []*Proc
	for _, k := range t.kids[pid] {
		c := t.get(k)
		if c == nil {
			continue
		}
		if parent != nil && !parent.Start.IsZero() && !c.Start.IsZero() && c.Start.Before(parent.Start) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// alive reports whether id still runs (same pid and start time).
func (t *table) alive(id procID) (*Proc, bool) {
	p := t.get(id.pid)
	if p == nil || p.Zombie || startKey(p.Start) != id.start {
		return nil, false
	}
	return p, true
}

func startKey(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// Children implements ownership.Tree: pid's live children, without zombies.
func (t *table) Children(pid int) []int {
	var out []int
	for _, c := range t.children(pid) {
		if !c.Zombie {
			out = append(out, c.PID)
		}
	}
	return out
}

// Name implements ownership.Tree.
func (t *table) Name(pid int) string {
	if p := t.procs[pid]; p != nil {
		return p.Name
	}
	return ""
}

// Argv implements ownership.Tree.
func (t *table) Argv(pid int) []string { return t.src.Argv(pid) }

// Parent implements ownership.Tree.
func (t *table) Parent(pid int) int {
	if p := t.procs[pid]; p != nil {
		return p.PPID
	}
	return 0
}

// Group implements ownership.Tree: the live members of root's process group when root
// leads one.
func (t *table) Group(root int) []int {
	r := t.procs[root]
	if r == nil || r.PGID != r.PID || r.PGID <= 0 {
		return nil
	}
	var out []int
	for _, pid := range t.group[r.PGID] {
		if p := t.get(pid); p != nil && !p.Zombie {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// subtree returns root and its descendants (root first).
func (t *table) subtree(root *Proc) []*Proc {
	out := []*Proc{root}
	seen := map[int]bool{root.PID: true}
	for i := 0; i < len(out); i++ {
		for _, c := range t.children(out[i].PID) {
			if !seen[c.PID] {
				seen[c.PID] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// busy reports whether the shell runs a command: a live non-shell process under it, or
// (where CPU time is known) the tree used the CPU since the last tick. A process counted
// directly (an orphaned background job) is its own command.
func (t *table) busy(top *Proc, sh *shell, dt time.Duration) treeSample {
	tree := t.subtree(top)
	s := treeSample{running: !ownership.IsShell(top.Name), cpuKnown: true, ioKnown: true, pids: make(map[int]int64, len(tree))}
	for _, p := range tree {
		if p.Zombie {
			continue
		}
		s.pids[p.PID] = startKey(p.Start)
		if p != top && !ownership.IsShell(p.Name) {
			s.running = true
		}
		if p.CPUKnown {
			s.cpu += p.CPU
		} else {
			s.cpuKnown = false
		}
		if p.IOKnown {
			s.io += p.IO
		} else {
			s.ioKnown = false
		}
	}
	if s.cpuKnown && sh.cpuKnown && dt > 0 {
		if used := s.cpu - sh.cpu; used > 0 && float64(used) >= busyCPU*float64(dt) {
			s.usedCPU = true
			s.running = true
		}
	}
	return s
}

// treeSample is one tick's reading of a shell's process tree.
type treeSample struct {
	running           bool
	cpu               time.Duration
	cpuKnown, usedCPU bool
	io                uint64
	ioKnown           bool
	pids              map[int]int64
}

// Tick takes one process snapshot, updates every session's shells and returns the
// sessions whose report changed (key → shells). roots maps each hosted session key
// ("chat:<id>", "task:<id>") to its agent process id; a session missing from roots has
// ended, and its shells are tracked (dangling) until they exit.
func (tr *Tracker) Tick(roots map[string]int) map[string]activity.Procs {
	tr.mu.Lock()
	idle := len(roots) == 0 && len(tr.sessions) == 0
	tr.mu.Unlock()
	if idle {
		return nil // nothing hosted, nothing dangling: no snapshot
	}
	procs, err := tr.opts.Source.Snapshot()
	if err != nil {
		return nil // keep what we know; the next tick retries
	}
	now := tr.opts.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	dt := time.Duration(0)
	if !tr.lastTick.IsZero() {
		dt = now.Sub(tr.lastTick)
	}
	tr.lastTick = now
	t := newTable(tr.opts.Source, procs)

	tr.adoptRootsLocked(t, roots)
	changed := map[string]activity.Procs{}
	usedArgv := map[procID]bool{}
	// A nested agent that is another session's root is a link: its tree is that
	// session's.
	rootPIDs := map[int]bool{}
	for _, pid := range roots {
		rootPIDs[pid] = true
	}
	tk := tickScan{t: t, now: now, dt: dt, isRoot: func(pid int) bool { return rootPIDs[pid] }}
	for key, s := range tr.sessions {
		if _, hosted := roots[key]; !hosted {
			s.root = 0
		}
		found, rootAlive := tr.walkSessionLocked(s, tk)
		if !rootAlive {
			s.own, s.use = nil, AgentUse{}
		}
		tr.sweepShellsLocked(key, s, found, tk)
		for id := range s.shells {
			usedArgv[id] = true
		}
		rep := report(s)
		if !s.hasReport || !sameReport(rep, s.reported) {
			if s.hasReport || len(rep) > 0 {
				changed[key] = rep
			}
			s.reported, s.hasReport = rep, true
		}
		if s.root == 0 && len(s.shells) == 0 {
			delete(tr.sessions, key)
		}
	}
	tr.pruneExitedLocked(now)
	for id := range tr.argv {
		if !usedArgv[id] {
			delete(tr.argv, id)
		}
	}
	return changed
}

// tickScan is what one Tick's per-session phases share: the snapshot's table, the time
// and the time since the previous tick, and whether a pid is a hosted session's root.
type tickScan struct {
	t      *table
	now    time.Time
	dt     time.Duration
	isRoot func(pid int) bool
}

// adoptRootsLocked makes a session for every hosted key and records its agent process
// (and that process's start time) when it changed.
func (tr *Tracker) adoptRootsLocked(t *table, roots map[string]int) {
	for key, pid := range roots {
		s := tr.sessions[key]
		if s == nil {
			s = &session{shells: map[procID]*shell{}}
			tr.sessions[key] = s
		}
		if s.root != pid {
			s.root, s.rootStart, s.own = pid, time.Time{}, nil
			if p := t.get(pid); p != nil {
				s.rootStart = p.Start
			}
		}
	}
}

// walkSessionLocked walks a session's live agent process: it samples the agent's own
// processes and tracks every node under it. found is the nodes' ids; rootAlive is false
// when the session has no live agent process.
func (tr *Tracker) walkSessionLocked(s *session, tk tickScan) (found map[procID]bool, rootAlive bool) {
	found = map[procID]bool{}
	if s.root <= 0 {
		return found, false
	}
	t := tk.t
	root := t.get(s.root)
	if root == nil || root.Zombie || (!s.rootStart.IsZero() && !root.Start.Equal(s.rootStart)) {
		return found, false
	}
	nodes := ownership.Walk(t, root.PID, tk.isRoot)
	s.sampleAgent(t.agentOwn(root, nodes), tk.dt)
	parentOf := map[int]procID{}
	for _, n := range nodes {
		if p := t.get(n.PID); p != nil {
			parentOf[n.PID] = procID{p.PID, startKey(p.Start)}
		}
	}
	for _, n := range nodes {
		p := t.get(n.PID)
		if p == nil {
			continue
		}
		id := procID{p.PID, startKey(p.Start)}
		found[id] = true
		sh := s.shells[id]
		if sh == nil {
			sh = &shell{id: id, start: p.Start, since: tk.now}
			s.shells[id] = sh
		}
		sh.kind, sh.agent, sh.orphan, sh.parent = n.Kind, n.Agent, n.Orphan, procID{}
		if n.Parent != 0 {
			sh.parent = parentOf[n.Parent]
		}
		if !sh.cmdFinal {
			sh.cmd, sh.cmdFinal = tr.command(t, p, tk.now)
		}
		sh.dangling = false
		tr.update(t, p, sh, tk.now, tk.dt)
	}
	return found, true
}

// sweepShellsLocked handles a session's shells not found under its agent: one that
// exited is dropped (a shell is recorded as exited), one that still runs is dangling.
func (tr *Tracker) sweepShellsLocked(key string, s *session, found map[procID]bool, tk tickScan) {
	for id, sh := range s.shells {
		if found[id] {
			continue
		}
		p, ok := tk.t.alive(id)
		if !ok {
			if sh.kind == protocol.NodeShell {
				tr.exited[key] = append(tr.exited[key], ExitedShell{PID: id.pid, StartedAt: sh.start.UTC(), Command: sh.cmd, At: tk.now.UTC()})
			}
			delete(s.shells, id)
			continue
		}
		sh.dangling = true // still runs, no longer under the agent
		tr.update(tk.t, p, sh, tk.now, tk.dt)
	}
}

// agentOwn lists the agent's own processes: root and the processes under it that Walk
// looked through, stopping at every node it listed (shells, servers, nested agents), whose
// subtrees are theirs.
func (t *table) agentOwn(root *Proc, nodes []ownership.ProcNode) []*Proc {
	stop := make(map[int]bool, len(nodes))
	for _, n := range nodes {
		stop[n.PID] = true
	}
	out := []*Proc{root}
	seen := map[int]bool{root.PID: true}
	for i := 0; i < len(out); i++ {
		for _, c := range t.children(out[i].PID) {
			if !seen[c.PID] && !stop[c.PID] && !c.Zombie {
				seen[c.PID] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// sampleAgent records the agent's own processes at this tick and their CPU use since the
// previous one. A process that joined since then counts all its CPU time as new.
func (s *session) sampleAgent(procs []*Proc, dt time.Duration) {
	own := make(map[int]ownMark, len(procs))
	known := s.own != nil && dt > 0
	var used time.Duration
	for _, p := range procs {
		if !p.CPUKnown {
			known = false
			continue
		}
		key := startKey(p.Start)
		own[p.PID] = ownMark{start: key, cpu: p.CPU}
		if prev, ok := s.own[p.PID]; ok && prev.start == key {
			used += max(p.CPU-prev.cpu, 0)
		} else {
			used += p.CPU
		}
	}
	s.own, s.use = own, AgentUse{}
	if known {
		s.use = AgentUse{CPU: float64(used) / float64(dt), Known: true}
	}
}

// AgentUse returns session key's agent's own CPU use at the last tick (false: the
// tracker doesn't know the session, or its agent process was gone at that tick).
func (tr *Tracker) AgentUse(key string) (AgentUse, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	s := tr.sessions[key]
	if s == nil || s.own == nil {
		return AgentUse{}, false
	}
	return s.use, true
}

func (tr *Tracker) update(t *table, p *Proc, sh *shell, now time.Time, dt time.Duration) {
	s := t.busy(p, sh, dt)
	if s.running != sh.busy {
		sh.busy, sh.since = s.running, now
	}
	if sh.sustainedCPU(now, dt, s.usedCPU) {
		sh.cpuAt = now
	}
	if sh.sampled {
		// Only growth counts: a sum drops when a process of the tree exits.
		if s.ioKnown && sh.ioKnown && s.io > sh.io {
			sh.ioAt = now
		}
		// A process that joined the tree (a polling loop's probe) is activity too.
		for pid, start := range s.pids {
			if old, ok := sh.pids[pid]; !ok || old != start {
				sh.ioAt = now
				break
			}
		}
	}
	sh.cpu, sh.cpuKnown = s.cpu, s.cpuKnown
	sh.io, sh.ioKnown, sh.pids, sh.sampled = s.io, s.ioKnown, s.pids, true
}

// cpuTick is one tick of a shell's CPU history: when it ended, how long it was, and
// whether the tree was on the CPU for busyCPU of it.
type cpuTick struct {
	at   time.Time
	dur  time.Duration
	busy bool
}

// sustainedCPU records the tick that ended at now and reports whether the tree's busy
// ticks within cpuWindow add up to cpuSustained.
func (sh *shell) sustainedCPU(now time.Time, dt time.Duration, busy bool) bool {
	if dt <= 0 {
		return false
	}
	sh.cpuTicks = append(sh.cpuTicks, cpuTick{at: now, dur: min(dt, cpuWindow), busy: busy})
	from := now.Add(-cpuWindow)
	sh.cpuTicks = slices.DeleteFunc(sh.cpuTicks, func(t cpuTick) bool { return !t.at.After(from) })
	var on time.Duration
	for _, t := range sh.cpuTicks {
		if t.busy {
			on += t.dur
		}
	}
	return busy && on >= cpuSustained
}

// argvSettle is how old a process must be before an argument-less command line is
// trusted: a snapshot taken between fork and exec sees the parent's image (a bare "sh").
const argvSettle = 2 * time.Second

// command returns p's cleaned command line and whether it is settled. A command line with
// arguments, or one read from a process older than argvSettle, is settled and cached per
// process; anything else is re-read on the next tick.
func (tr *Tracker) command(t *table, p *Proc, now time.Time) (string, bool) {
	id := procID{p.PID, startKey(p.Start)}
	if c, ok := tr.argv[id]; ok {
		return c, true
	}
	argv := t.src.Argv(p.PID)
	// Redacted here, where the command line enters the tracker: it is spooled and sent
	// to the hub, so a secret in argv never leaves the machine.
	c := shellint.Redact(CleanCommand(argv))
	if c == "" {
		c = p.Name
	}
	if len(argv) < 2 && (p.Start.IsZero() || now.Sub(p.Start) < argvSettle) {
		return c, false
	}
	tr.argv[id] = c
	return c, true
}

// report is the session's processes, oldest first: a process whose parent node is no
// longer tracked (it outlived it) hangs under the session.
func report(s *session) activity.Procs {
	list := make([]*shell, 0, len(s.shells))
	for _, sh := range s.shells {
		list = append(list, sh)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].start.Equal(list[j].start) {
			return list[i].start.Before(list[j].start)
		}
		return list[i].id.pid < list[j].id.pid
	})
	out := make(activity.Procs, 0, len(list))
	for _, sh := range list {
		parent := 0
		if _, ok := s.shells[sh.parent]; ok && sh.parent.pid > 0 && !sh.dangling {
			parent = sh.parent.pid
		}
		out = append(out, ownership.Proc{
			ProcNode: ownership.ProcNode{PID: sh.id.pid, Parent: parent, Kind: sh.kind, Agent: sh.agent, Orphan: sh.orphan},
			Start:    sh.start, Command: sh.cmd, Busy: sh.busy, Since: sh.since, Dangling: sh.dangling,
		})
	}
	return out
}

func sameReport(a, b activity.Procs) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.PID != y.PID || x.Parent != y.Parent || x.Kind != y.Kind || x.Busy != y.Busy || x.Dangling != y.Dangling || x.Command != y.Command {
			return false
		}
	}
	return true
}

// ErrNotFound means none of the named shells belongs to the session (any more).
var ErrNotFound = errors.New("no such shell in this session")

// Kill terminates shells of session key (all of them when idents is empty), each with
// its whole process tree: Terminate now, Kill whatever still runs after KillGrace. Only
// processes the tracker attributes to that session are touched, and only while their
// pid still has the same start time. It returns the pids it signalled.
func (tr *Tracker) Kill(key string, idents []protocol.ShellIdent) ([]int, error) {
	tr.mu.Lock()
	s := tr.sessions[key]
	var targets []procID
	if s != nil {
		for id, sh := range s.shells {
			if len(idents) == 0 {
				if sh.kind == protocol.NodeShell {
					targets = append(targets, id) // all: the shells (servers and agents only by name)
				}
				continue
			}
			for _, w := range idents {
				if w.PID == id.pid && startKey(w.StartedAt) == id.start {
					targets = append(targets, id)
				}
			}
		}
	}
	tr.mu.Unlock()
	if len(targets) == 0 {
		return nil, ErrNotFound
	}
	procs, err := tr.opts.Source.Snapshot()
	if err != nil {
		return nil, err
	}
	t := newTable(tr.opts.Source, procs)
	var victims []procID
	for _, id := range targets {
		p, ok := t.alive(id)
		if !ok {
			continue
		}
		for _, d := range t.subtree(p) {
			victims = append(victims, procID{d.PID, startKey(d.Start)})
		}
	}
	if len(victims) == 0 {
		return nil, ErrNotFound
	}
	var pids []int
	for _, v := range victims {
		if tr.opts.Killer.Terminate(v.pid) == nil {
			pids = append(pids, v.pid)
		}
	}
	tr.opts.AfterFunc(KillGrace, func() {
		procs, err := tr.opts.Source.Snapshot()
		if err != nil {
			return
		}
		t := newTable(tr.opts.Source, procs)
		for _, v := range victims {
			if _, ok := t.alive(v); ok {
				_ = tr.opts.Killer.Kill(v.pid)
			}
		}
	})
	return pids, nil
}

// Forget drops a session's record (its chat was discarded).
func (tr *Tracker) Forget(key string) {
	tr.mu.Lock()
	delete(tr.sessions, key)
	delete(tr.exited, key)
	tr.mu.Unlock()
}

// ProcProgress is one shell's activity, for stall detection
// (docs/design/stall-handling.md).
type ProcProgress struct {
	PID       int
	StartedAt time.Time
	Command   string
	Busy      bool
	Dangling  bool
	// CPUAt is the last tick its process tree's CPU use was sustained (busy ticks adding
	// up to cpuSustained of the last cpuWindow), IOAt the last tick it did I/O (its
	// summed I/O grew, or a process joined the tree); zero when not seen since the
	// tracker found it.
	CPUAt, IOAt time.Time
	// CPUKnown and IOKnown: the OS reports CPU / I/O for every process of its tree.
	CPUKnown, IOKnown bool
}

// ExitedShell is a shell whose process ended (At: the first tick it was gone).
type ExitedShell struct {
	PID       int
	StartedAt time.Time
	Command   string
	At        time.Time
}

// Progress is a session's shells with their activity.
type Progress struct {
	// Shells are the live shells, oldest first, at most protocol.MaxNodes.
	Shells []ProcProgress
	// Exited are the shells that exited within the last 10 minutes, oldest first.
	Exited []ExitedShell
}

// Progress returns session key's shells with their activity (false: the tracker knows
// none).
func (tr *Tracker) Progress(key string) (Progress, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.pruneExitedLocked(tr.opts.Now())
	s := tr.sessions[key]
	exited := tr.exited[key]
	if s == nil && len(exited) == 0 {
		return Progress{}, false
	}
	var out Progress
	out.Exited = append([]ExitedShell(nil), exited...)
	if s == nil {
		return out, true
	}
	list := make([]*shell, 0, len(s.shells))
	for _, sh := range s.shells {
		list = append(list, sh)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].start.Equal(list[j].start) {
			return list[i].start.Before(list[j].start)
		}
		return list[i].id.pid < list[j].id.pid
	})
	for _, sh := range list {
		if sh.kind != protocol.NodeShell {
			continue // servers and nested agents aren't commands the session waits on
		}
		if len(out.Shells) >= protocol.MaxNodes {
			break
		}
		out.Shells = append(out.Shells, ProcProgress{
			PID: sh.id.pid, StartedAt: sh.start.UTC(), Command: sh.cmd, Busy: sh.busy, Dangling: sh.dangling,
			CPUAt: utcOrZero(sh.cpuAt), IOAt: utcOrZero(sh.ioAt), CPUKnown: sh.cpuKnown, IOKnown: sh.ioKnown,
		})
	}
	return out, true
}

func utcOrZero(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

// pruneExitedLocked drops exited shells older than exitedKeep.
func (tr *Tracker) pruneExitedLocked(now time.Time) {
	for key, list := range tr.exited {
		i := 0
		for i < len(list) && now.Sub(list[i].At) >= exitedKeep {
			i++
		}
		switch {
		case i == len(list):
			delete(tr.exited, key)
		case i > 0:
			tr.exited[key] = append([]ExitedShell(nil), list[i:]...)
		}
	}
}
