package observe

import (
	"context"
	"encoding/json/jsontext"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// AgyDir is one agy account's data dir (~/.gemini/antigravity-cli). Account names it;
// "" for the default account.
type AgyDir struct {
	Account string
	Dir     string
}

// AgySource observes agy (Google Antigravity CLI) conversations (SYR-EE2KX). agy keeps
// each one in <dir>/conversations/<conversation id>.db, SQLite (WAL), written as the
// conversation goes (checked on agy 1.5.19):
//
//   - trajectory_metadata_blob: protobuf; older agy wrote the workspace there as a file
//     URI (field 7); 1.5.19 doesn't, and the workspace comes from history.jsonl
//     (agyHistory);
//   - steps(idx, step_type, status, step_payload, error_details, ...), one row per step,
//     updated in place as it runs. status: 2 running (a tool), 8 generating (the model),
//     3 done, 6 cancelled, 7 failed (error_details field 2 the message);
//   - step_payload is protobuf: 5.1 created (seconds, nanos), 5.9 token counts (2 in,
//     3 out); then by step_type:
//     14 user input (19.2 the prompt);
//     15 model response (20.1 its text, 20.3 a thinking summary, 20.7 the tool calls
//     it asks for); one with no tool calls ends the turn;
//     132 a tool call (5.4: 1 id, 2 name, 3 JSON args; 140.1 key/value args with
//     toolSummary, 140.2.1 the result);
//     101 messages agy injects: reminders (skipped) and background jobs' ends (see
//     agyjobs.go); 17 engine errors it retries, 23 unknown: skipped;
//   - gen_metadata: per model call, naming the model ("gemini-4-neon").
//
// Chats Syre runs itself (`agy acp`) are stored here too, under their ACP session id:
// the registry's managed set leaves them out.
//
// A sub-agent's conversation (invoke_subagent) is stored here too, its blob naming the
// conversation that started it (field 5): it isn't a session of its own but a job of
// its parent's (agyjobs.go), so it is left out.
//
// Liveness (SYR-X667E): agy holds an exclusive lock on <dir>/presence/<id>.lock while
// the conversation is open (flock on Unix, LockFileEx on Windows), so a conversation is
// alive while that lock is held and done once it is free. Where the lock can't be probed
// (an agy without presence files) the agy process holding the database (Linux) or the
// only agy in the conversation's cwd marks it alive, and one whose turn hasn't ended
// stays alive while an agy runs. Each agy process is matched to one conversation at most.
type AgySource struct {
	Dirs      func() []AgyDir
	Procs     CodexProcs
	Cwd       func(pid int) string
	OpenFiles func(pid int) []string
	// ProcTTL overrides procTableTTL (negative: every time).
	ProcTTL time.Duration
	// LockProbe overrides agyLockProbe (tests).
	LockProbe func(path string) agyLock
	// FileHolders overrides fileHolderPIDs (tests): returns PIDs holding path open.
	FileHolders func(path string) []int
	// ProbeDir reports a scratch dir Syre's own probes run agy in (agy -p /usage): an agy
	// there is never matched to a conversation, so it can't lend its process (or its
	// cwd) to one the user started. nil: none.
	ProbeDir func(dir string) bool

	mu         sync.Mutex
	alive      map[string]string // conversations alive at the last discovery → .db
	hist       map[string]*agyHistory
	sums       map[string]*agySummaries
	meta       *lru[string, *agyDBMeta]   // .db → what was read from it
	unfinished *lru[string, bool]         // .db → its last step read had not finished
	counts     *lru[string, agyStepCount] // .db → its steps, as last counted
	reads      *lru[string, agyReadMark]
	procCwds   *lru[string, string] // .db → the cwd of the agy process matched to it
	finder     *procFinder
	// metaOpens counts database opens for metadata (tests).
	metaOpens int
}

// agyLock is what a presence lock probe tells.
type agyLock int

const (
	agyLockUnknown agyLock = iota
	agyLockHeld
	agyLockFree
)

// agyDBMeta is what discovery reads from a conversation's database: the blob's
// workspace and parent (a sub-agent's) and when its first step was created. It is read
// again only when the database changed (mod, size) and something is still missing.
type agyDBMeta struct {
	mod     time.Time
	size    int64
	cwd     string
	parent  string
	created time.Time
}

// agyReadMark is the conversation as last read to its end: a Read of an unchanged
// conversation continuing from next has nothing new and doesn't open it.
type agyReadMark struct {
	mod  time.Time
	size int64
	next int64
}

// agyCacheMax bounds the per-conversation caches.
const agyCacheMax = 4096

// agyReadMax caps the steps one Read turns into events.
const agyReadMax = 500

// Agent implements Source.
func (a *AgySource) Agent() string { return "agy" }

// agyConv is one conversation during a discovery.
type agyConv struct {
	s         Session
	key       string
	lockPath  string
	sum       agySummary
	candidate bool // changed within the window, or alive at the last discovery
	wasAlive  bool
	lock      agyLock
	proc      *agentProc
}

// Discover implements Source. A conversation's change time is the later of its
// database's and its WAL's; its size is their sum.
func (a *AgySource) Discover(ctx context.Context, since time.Time) ([]Session, error) {
	if a.Dirs == nil {
		return nil, nil
	}
	a.mu.Lock()
	prevAlive := a.alive
	a.mu.Unlock()
	procs := a.interactive(false)
	var convs []*agyConv
	seen := map[string]bool{}
	for _, d := range a.Dirs() {
		if d.Dir == "" || seen[d.Dir] {
			continue
		}
		seen[d.Dir] = true
		hist := a.history(d.Dir)
		sums := a.summaries(ctx, d.Dir)
		files, _ := filepath.Glob(filepath.Join(d.Dir, "conversations", "*.db"))
		for _, path := range files {
			mod, size, err := sqliteStamp(path)
			if err != nil {
				continue
			}
			id := strings.TrimSuffix(filepath.Base(path), ".db")
			key := "agy/" + d.Account + "/" + id
			_, wasAlive := prevAlive[key]
			sum := sums[id]
			c := &agyConv{key: key, wasAlive: wasAlive, candidate: !mod.Before(since) || wasAlive,
				lockPath: filepath.Join(d.Dir, "presence", id+".lock"), sum: sum,
				s: Session{Agent: "agy", Store: StoreAgy, Account: d.Account, ID: id, Path: path, Title: textutil.EllipsizeBytes(sum.title, 200), Size: size, ModTime: mod}}
			a.mu.Lock()
			c.s.Cwd = hist.cwd(id, time.Time{})
			a.mu.Unlock()
			if c.s.Cwd == "" && (c.candidate || len(procs) > 0) {
				// history.jsonl only knows the conversations a user prompted: a sub-agent's is
				// found here, and isn't a session (it is its parent's job).
				m := a.dbMeta(ctx, path, mod, size)
				if m.parent != "" && m.parent != id {
					continue
				}
				a.mu.Lock()
				c.s.Cwd = hist.cwd(id, m.created)
				a.mu.Unlock()
				if c.s.Cwd == "" {
					c.s.Cwd = m.cwd
				}
			}
			if c.s.Cwd == "" {
				a.mu.Lock()
				c.s.Cwd = a.procCwds.value(path)
				a.mu.Unlock()
			}
			convs = append(convs, c)
		}
	}
	a.match(convs, procs)

	nowAlive := map[string]string{}
	var out []Session
	for _, c := range convs {
		alive := false
		switch c.lock {
		case agyLockHeld:
			alive = true
		case agyLockUnknown:
			a.mu.Lock()
			unfinished := a.unfinished.value(c.s.Path)
			a.mu.Unlock()
			alive = c.proc != nil || c.wasAlive && unfinished && len(procs) > 0
		case agyLockFree:
		}
		if !alive && !c.candidate {
			continue
		}
		s := c.s
		switch {
		case alive:
			nowAlive[c.key] = s.Path
			s.Alive = true
			if c.sum.status.chatStatus() != "" {
				// The summary's status, when it covers every step; else the steps decide.
				s.Status = c.sum.liveStatus(a.stepCount(ctx, s.Path, s.ModTime, s.Size))
			}
			if c.proc != nil {
				s.PID, s.Ancestors = c.proc.pid, c.proc.ancestors
				if s.Cwd == "" && c.proc.cwd != "" {
					s.Cwd = c.proc.cwd
					a.mu.Lock()
					if a.procCwds == nil {
						a.procCwds = newLRU[string, string](agyCacheMax)
					}
					a.procCwds.put(s.Path, s.Cwd) // kept once the process is gone
					a.mu.Unlock()
				}
			}
		case c.wasAlive:
			s.Status = protocol.ChatStatusDone
		}
		out = append(out, s)
	}
	a.mu.Lock()
	a.alive = nowAlive
	a.mu.Unlock()
	return out, nil
}

// agyMatch is the state AgySource.match carries through its matching passes.
type agyMatch struct {
	a       *AgySource
	probe   func(string) agyLock
	convs   []*agyConv
	procs   []agentProc
	cands   []*agyConv
	claimed map[int]bool
}

// match decides which conversations an agy holds, setting each one's lock and proc:
//
//  1. candidates: the presence lock; then the process holding the database or lock open
//     (where open files are listed); then, newest first, the only unmatched agy in the
//     conversation's cwd;
//  2. a candidate alive by its lock with no cwd: the only agy still unmatched (it
//     started the conversation from a prompt history doesn't record);
//  3. an agy still unmatched: the newest conversation in its cwd, if its lock is held
//     (or can't be probed), as when syred starts while agy sits idle.
//
// A lock that is free means no agy holds the conversation, whatever its cwd.
func (a *AgySource) match(convs []*agyConv, procs []agentProc) {
	probe := a.LockProbe
	if probe == nil {
		probe = agyLockProbe
	}
	m := &agyMatch{a: a, probe: probe, convs: convs, procs: procs, claimed: map[int]bool{}}
	m.probeCandidates()
	if len(m.procs) == 0 {
		return
	}
	// Newest first: an agy in a dir is matched to the conversation it wrote last.
	slices.SortStableFunc(m.cands, func(x, y *agyConv) int { return y.s.ModTime.Compare(x.s.ModTime) })
	if a.OpenFiles != nil {
		m.byOpenFiles()
	}
	if holders := a.FileHolders; holders != nil || a.OpenFiles == nil {
		if holders == nil {
			holders = fileHolderPIDs
		}
		m.byLockHolders(holders)
	}
	m.byCwd()
	m.loneNoCwd()
	m.idleProcs()
}

// claim matches conversation c to process p.
func (m *agyMatch) claim(c *agyConv, p *agentProc) {
	c.proc, m.claimed[p.pid] = p, true
}

// inCwd is the only unclaimed agy in cwd (nil: none or several).
func (m *agyMatch) inCwd(cwd string) *agentProc {
	var found *agentProc
	for i := range m.procs {
		p := &m.procs[i]
		if m.claimed[p.pid] || p.cwd == "" || !pathutil.SameDir(p.cwd, cwd) {
			continue
		}
		if found != nil {
			return nil // two in one dir: which conversation is whose is unknown
		}
		found = p
	}
	return found
}

// probeCandidates probes each candidate's lock, and refreshes the process list
// when a held candidate has no cwd.
func (m *agyMatch) probeCandidates() {
	for _, c := range m.convs {
		if c.candidate {
			c.lock = m.probe(c.lockPath)
			m.cands = append(m.cands, c)
		}
	}
	for _, c := range m.cands {
		if c.lock == agyLockHeld && c.s.Cwd == "" {
			// It may be matched to the only unmatched agy below, and the cached process list
			// may be older than the conversation: an agy started since would be missing, and
			// another (Syre's agy -p /usage, say) mistaken for it.
			m.procs = m.a.interactive(true)
			break
		}
	}
}

// byOpenFiles claims, for each conversation whose lock isn't free, the unclaimed
// process holding its database or lock open.
func (m *agyMatch) byOpenFiles() {
	byOpen := slices.Clone(m.cands)
	for _, c := range m.convs {
		if !c.candidate {
			byOpen = append(byOpen, c) // a file held open needs no probe
		}
	}
	for _, c := range byOpen {
		if c.lock == agyLockFree {
			continue
		}
		for i := range m.procs {
			p := &m.procs[i]
			if m.claimed[p.pid] {
				continue
			}
			if slices.ContainsFunc(p.open, func(f string) bool {
				return strings.HasPrefix(f, c.s.Path) || f == c.lockPath
			}) {
				m.claim(c, p)
				break
			}
		}
	}
}

// byLockHolders claims, for each unmatched candidate with a held lock, the first
// unclaimed process holders reports holding its lock file.
func (m *agyMatch) byLockHolders(holders func(string) []int) {
	byPID := make(map[int]*agentProc, len(m.procs))
	for i := range m.procs {
		byPID[m.procs[i].pid] = &m.procs[i]
	}
	for _, c := range m.cands {
		if c.proc != nil || c.lock != agyLockHeld {
			continue
		}
		for _, pid := range holders(c.lockPath) {
			if p := byPID[pid]; p != nil && !m.claimed[p.pid] {
				m.claim(c, p)
				break
			}
		}
	}
}

// byCwd claims, for each unmatched candidate with a cwd whose lock isn't free,
// the only unclaimed agy in that cwd.
func (m *agyMatch) byCwd() {
	for _, c := range m.cands {
		if c.proc != nil || c.lock == agyLockFree || c.s.Cwd == "" {
			continue
		}
		if p := m.inCwd(c.s.Cwd); p != nil {
			m.claim(c, p)
		}
	}
}

// loneNoCwd claims the only unclaimed agy for the only unmatched held candidate
// without a cwd.
func (m *agyMatch) loneNoCwd() {
	var noCwd []*agyConv
	for _, c := range m.cands {
		if c.proc == nil && c.lock == agyLockHeld && c.s.Cwd == "" {
			noCwd = append(noCwd, c)
		}
	}
	if len(noCwd) == 1 {
		var free []*agentProc
		for i := range m.procs {
			if !m.claimed[m.procs[i].pid] {
				free = append(free, &m.procs[i])
			}
		}
		if len(free) == 1 {
			m.claim(noCwd[0], free[0])
		}
	}
}

// idleProcs matches each agy still unmatched (and alone in its cwd) to the newest
// unchanged conversation in its cwd, if that conversation's lock isn't free.
func (m *agyMatch) idleProcs() {
	// Conversations that didn't change, for agy processes still unmatched.
	var rest []*agyConv
	for _, c := range m.convs {
		if !c.candidate && c.s.Cwd != "" {
			rest = append(rest, c)
		}
	}
	slices.SortStableFunc(rest, func(x, y *agyConv) int { return y.s.ModTime.Compare(x.s.ModTime) })
	for i := range m.procs {
		p := &m.procs[i]
		if m.claimed[p.pid] || p.cwd == "" || m.inCwd(p.cwd) == nil {
			continue
		}
		for _, c := range rest {
			if c.proc != nil || !pathutil.SameDir(c.s.Cwd, p.cwd) {
				continue
			}
			if c.lock = m.probe(c.lockPath); c.lock != agyLockFree {
				m.claim(c, p)
			}
			break // only the newest in its cwd
		}
	}
}

func (a *AgySource) procFinder() *procFinder {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finder == nil {
		a.finder = &procFinder{procs: a.Procs, cwd: a.Cwd, openFiles: a.OpenFiles, ttl: a.ProcTTL, isAgent: isAgyName,
			isServer: func(argv []string) bool {
				// Syre's own agy chats: agy acp [--dangerously-skip-permissions].
				return len(argv) > 1 && argv[1] == "acp"
			}}
	}
	return a.finder
}

// interactive lists the agy processes that aren't serving Syre (agy acp); fresh
// lists them again even if the cached list is still fresh.
func (a *AgySource) interactive(fresh bool) []agentProc {
	f := a.procFinder()
	if fresh {
		f.mu.Lock()
		f.at = time.Time{}
		f.mu.Unlock()
	}
	var out []agentProc
	for _, p := range f.running() {
		if !p.server && (a.ProbeDir == nil || p.cwd == "" || !a.ProbeDir(p.cwd)) {
			out = append(out, p)
		}
	}
	return out
}

// isAgyName reports an agy executable.
func isAgyName(name string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(filepath.ToSlash(name))), ".exe") == "agy"
}

// history is dir's history.jsonl, brought up to date.
func (a *AgySource) history(dir string) *agyHistory {
	a.mu.Lock()
	defer a.mu.Unlock()
	h := a.hist[dir]
	if h == nil {
		if a.hist == nil {
			a.hist = map[string]*agyHistory{}
		}
		h = &agyHistory{path: filepath.Join(dir, "history.jsonl")}
		a.hist[dir] = h
	}
	h.update()
	return h
}

// summaries returns the cached titles and run statuses of dir's conversations, by
// conversation id. The map is shared: callers only read it.
func (a *AgySource) summaries(ctx context.Context, dir string) map[string]agySummary {
	a.mu.Lock()
	s := a.sums[dir]
	if s == nil {
		if a.sums == nil {
			a.sums = map[string]*agySummaries{}
		}
		s = &agySummaries{path: filepath.Join(dir, "conversation_summaries.db")}
		a.sums[dir] = s
	}
	a.mu.Unlock()
	// s has its own lock, held across its database read: a.mu stays free for the other
	// conversations' work meanwhile.
	return s.snapshot(ctx)
}

// dbMeta reads the conversation's workspace from its blob (field 7, or 1.1, a file URI)
// and its first step's creation time. Both are kept once found; the database is opened
// again only after it changed while one is still missing.
func (a *AgySource) dbMeta(ctx context.Context, path string, mod time.Time, size int64) agyDBMeta {
	a.mu.Lock()
	m, ok := a.meta.get(path)
	a.mu.Unlock()
	if ok && (m.cwd != "" && !m.created.IsZero() || m.mod.Equal(mod) && m.size == size) {
		return *m
	}
	if !ok {
		m = &agyDBMeta{}
	}
	next := *m
	next.mod, next.size = mod, size
	if db, err := openReadOnlySQLite(path); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if next.cwd == "" {
			var blob []byte
			if db.QueryRowContext(ctx, `SELECT data FROM trajectory_metadata_blob LIMIT 1`).Scan(&blob) == nil {
				next.cwd = fileURIPath(pbString(blob, 7))
				if next.cwd == "" {
					next.cwd = fileURIPath(pbString(blob, 1, 1))
				}
				next.parent = pbString(blob, 5)
			}
		}
		if next.created.IsZero() {
			var p []byte
			if db.QueryRowContext(ctx, `SELECT step_payload FROM steps ORDER BY idx LIMIT 1`).Scan(&p) == nil {
				next.created = agyStepTime(p)
			}
		}
		cancel()
		db.Close()
	}
	a.mu.Lock()
	a.metaOpens++
	if a.meta == nil {
		a.meta = newLRU[string, *agyDBMeta](agyCacheMax)
	}
	a.meta.put(path, &next)
	a.mu.Unlock()
	return next
}

// agyStepCount is how many steps a conversation's database held at (mod, size).
type agyStepCount struct {
	mod  time.Time
	size int64
	n    int64
}

// stepCount counts the conversation's steps, again only after its database changed;
// -1 when it can't be read (tried again next time).
func (a *AgySource) stepCount(ctx context.Context, path string, mod time.Time, size int64) int64 {
	a.mu.Lock()
	c, ok := a.counts.get(path)
	a.mu.Unlock()
	if ok && c.mod.Equal(mod) && c.size == size {
		return c.n
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return -1
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var n int64
	if db.QueryRowContext(ctx, `SELECT COUNT(*) FROM steps`).Scan(&n) != nil {
		return -1
	}
	a.mu.Lock()
	if a.counts == nil {
		a.counts = newLRU[string, agyStepCount](agyCacheMax)
	}
	a.counts.put(path, agyStepCount{mod: mod, size: size, n: n})
	a.mu.Unlock()
	return n
}

// fileURIPath is a file:// URI's local path ("" for anything else).
func fileURIPath(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return ""
	}
	p := u.Path
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:] // /C:/Users/... on Windows
	}
	return filepath.FromSlash(p)
}

// agyStep is one row of a conversation's steps table.
type agyStep struct {
	Idx     int64
	Type    int
	Status  int
	Payload []byte
	Error   []byte
}

// agy step statuses.
const (
	agyRunning    = 2
	agyDone       = 3
	agyCancelled  = 6
	agyFailed     = 7
	agyGenerating = 8
)

func agyFinished(status int) bool {
	return status == agyDone || status == agyCancelled || status == agyFailed
}

// agyTurnOpen reports whether a conversation's latest turn is still in progress after
// reading steps. A turn stays open across the gap between finished steps (after a user
// prompt, a model response that asked for tool calls, or a completed tool call) until a
// model response finishes with no tool calls or is cancelled.
func agyTurnOpen(steps []agyStep, prev bool) bool {
	open := prev
	for _, st := range steps {
		switch st.Type {
		case 14:
			open = true
		case 132:
			open = st.Status != agyCancelled
		case 15:
			if !agyFinished(st.Status) {
				open = true
			} else if st.Status == agyCancelled || len(pbAll(pbBytes(st.Payload, 20), 7)) == 0 {
				open = false
			} else {
				open = true
			}
		default:
			if !agyFinished(st.Status) {
				open = true
			}
		}
	}
	return open
}

// Read implements Source. The offset is the idx of the first step not yet finished
// when last read: finished steps never change, so they are read once; an unfinished
// one is reported as in progress and read again until it finishes.
//
// The offset counts steps, not bytes, so the registry never sees a read reach the end
// and asks again every poll: a conversation that didn't change since it was last read
// from this offset isn't opened again.
func (a *AgySource) Read(ctx context.Context, s Session, offset int64) ([]protocol.AgentChatEvent, int64, error) {
	a.mu.Lock()
	mark, ok := a.reads.get(s.Path)
	a.mu.Unlock()
	if ok && mark.mod.Equal(s.ModTime) && mark.size == s.Size && mark.next == offset {
		return nil, offset, nil
	}
	db, err := openReadOnlySQLite(s.Path)
	if err != nil {
		return nil, offset, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT idx, step_type, status, step_payload, error_details FROM steps WHERE idx >= ? ORDER BY idx LIMIT ?`, offset, agyReadMax)
	if err != nil {
		return nil, offset, err
	}
	var steps []agyStep
	for rows.Next() {
		var st agyStep
		if rows.Scan(&st.Idx, &st.Type, &st.Status, &st.Payload, &st.Error) == nil {
			steps = append(steps, st)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, offset, err
	}
	model := ""
	var gen []byte
	if db.QueryRowContext(ctx, `SELECT data FROM gen_metadata ORDER BY idx DESC LIMIT 1`).Scan(&gen) == nil {
		model = agyModel(gen)
	}
	evs, next := AgyEvents(s.ID, steps, offset)
	for i := range evs {
		if evs[i].Model == "" {
			evs[i].Model = model
		}
	}
	a.mu.Lock()
	if a.reads == nil {
		a.reads = newLRU[string, agyReadMark](agyCacheMax)
	}
	if a.unfinished == nil {
		a.unfinished = newLRU[string, bool](agyCacheMax)
	}
	if len(steps) < agyReadMax { // read to the end: the next read waits for a change
		a.reads.put(s.Path, agyReadMark{mod: s.ModTime, size: s.Size, next: next})
		a.unfinished.put(s.Path, agyTurnOpen(steps, a.unfinished.value(s.Path)))
	} else {
		a.reads.delete(s.Path)
	}
	a.mu.Unlock()
	return evs, next, nil
}

// agyModel finds the model name in a gen_metadata record: the first string field (at
// any depth) that names one.
func agyModel(b []byte) string {
	var found string
	var walk func(b []byte, depth int)
	walk = func(b []byte, depth int) {
		pbEach(b, func(_ uint64, v pbValue) {
			if found != "" || !v.isLen {
				return
			}
			s := string(v.Bytes)
			for _, p := range []string{"gemini-", "claude-", "gpt-"} {
				if strings.HasPrefix(s, p) && len(s) < 80 && !strings.ContainsAny(s, " \n/") {
					found = s
					return
				}
			}
			if depth < 4 {
				walk(v.Bytes, depth+1)
			}
		})
	}
	walk(b, 0)
	return found
}

// AgyEvents turns steps (in idx order, from offset) into normalized events and returns
// the offset to read from next: past the last step of the finished prefix.
//
//   - 14 user input: user_message, status working;
//   - 15 model response: its text as a message; one asking for no tool calls ends the
//     turn (turn_end, status idle), cancelled ends it cancelled; still generating:
//     status working;
//   - 132 tool call: tool_call running, then completed (with the result), failed (with
//     the error) or cancelled; one that starts or ends a background job (agyCallJob)
//     also a job event;
//   - update_steps (a 132 step): also a plan event once it is done;
//   - 101 message: the end of a background job (agyMessageJob), with the end of the
//     async run_command's tool call;
//   - everything else is skipped.
//
// Reading stops at the first unfinished step: the steps after it are read once it
// finishes, so nothing is reported twice. A run_command gone async counts as finished:
// it runs on while the model goes on, and its end comes as a message.
func AgyEvents(sessionID string, steps []agyStep, offset int64) ([]protocol.AgentChatEvent, int64) {
	var out []protocol.AgentChatEvent
	var status protocol.ChatStatus
	next := offset
	add := func(ev protocol.AgentChatEvent, at time.Time) {
		ev.At, ev.AgentSessionID = at, sessionID
		if ev.Kind == protocol.EventStatus {
			if ev.Status == status {
				return
			}
			status = ev.Status
		}
		out = append(out, ev)
	}
	for _, st := range steps {
		at := agyStepTime(st.Payload)
		// A command gone async stays running until it ends while the conversation goes
		// on: it is read once, and its end comes as a message (agyMessageJob).
		done := agyFinished(st.Status) || agyBackgrounded(st)
		switch st.Type {
		case 101:
			if !done {
				break
			}
			j, tc := agyMessageJob(sessionID, st.Payload)
			if tc != nil {
				add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
			}
			if j != nil {
				add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, at)
			}
		case 14:
			if !done {
				break
			}
			if prompt := strings.TrimSpace(pbString(st.Payload, 19, 2)); prompt != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, MessageID: agyStepID(sessionID, st.Idx), Text: redactCut(prompt, claudePromptMax)}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
			}
		case 15:
			if !done {
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
				break
			}
			resp := pbBytes(st.Payload, 20)
			if text := strings.TrimSpace(pbString(resp, 1)); text != "" {
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventMessage, MessageID: agyStepID(sessionID, st.Idx), Text: redactCut(text, claudeMessageMax)}, at)
			}
			if u := agyUsage(st.Payload); u != nil {
				add(protocol.AgentChatEvent{Kind: protocol.EventUsage, Usage: u}, at)
			}
			switch {
			case st.Status == agyCancelled:
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopCancelled}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}, at)
			case len(pbAll(resp, 7)) == 0:
				add(protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, StopReason: protocol.StopEndTurn}, at)
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle}, at)
			}
		case 132:
			tc := agyToolCall(st.Payload)
			switch st.Status {
			case agyDone:
				tc.Status = protocol.ToolCompleted
				if tc.Name == "update_steps" {
					if plan := agyPlan(pbBytes(st.Payload, 5, 4, 3)); plan != nil {
						add(protocol.AgentChatEvent{Kind: protocol.EventPlan, Plan: plan}, at)
					}
				}
				rawOut := pbString(st.Payload, 140, 2, 1)
				tc.Output = chat.Redact(textutil.EllipsizeBytes(rawOut, 4000))
				if tc.Kind == protocol.ToolExecute {
					if code, ok := agyOutputExitCode(rawOut); ok {
						tc.ExitCode = &code
						if code != 0 {
							tc.Status = protocol.ToolFailed
						}
					}
				}
			case agyFailed:
				tc.Status = protocol.ToolFailed
				tc.Output = chat.Redact(textutil.EllipsizeBytes(pbString(st.Error, 2), 4000))
			case agyCancelled:
				tc.Status = protocol.ToolFailed
				tc.Output = "cancelled"
			default:
				add(protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusWorking}, at)
			}
			add(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: tc}, at)
			if j := agyCallJob(sessionID, st, tc); j != nil {
				add(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j}, at)
			}
		}
		if !done {
			return out, next
		}
		next = st.Idx + 1
	}
	return out, next
}

func agyStepID(sessionID string, idx int64) string {
	return "agy:" + sessionID + ":" + strconv.FormatInt(idx, 10)
}

// agyStepTime is the step's creation time (5.1: seconds, nanos); zero when absent.
func agyStepTime(p []byte) time.Time {
	ts := pbBytes(p, 5, 1)
	if ts == nil {
		return time.Time{}
	}
	return time.Unix(int64(pbInt(ts, 1)), int64(pbInt(ts, 2))).UTC()
}

// agyUsage is the step's token counts (5.9: 2 input, 3 output), nil when absent.
func agyUsage(p []byte) *protocol.AgentTokenUsage {
	u := pbBytes(p, 5, 9)
	in, out := pbInt(u, 2), pbInt(u, 3)
	if in == 0 && out == 0 {
		return nil
	}
	return &protocol.AgentTokenUsage{InputTokens: int64(in), OutputTokens: int64(out)}
}

// agyOutputExitCode reads the exit code from a run_command output's header
// ("Command exited with code N.", optionally preceded by Created At / Completed At or a
// truncation banner, and always before "Command output:").
func agyOutputExitCode(s string) (int, bool) {
	head, _, _ := strings.Cut(s, "\nCommand output:")
	m := agyExitCode.FindStringSubmatch(head)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// agyToolCall describes a type-132 step's tool call (status running).
func agyToolCall(p []byte) *protocol.AgentToolCall { return agyCallFrom(pbBytes(p, 5, 4)) }

// agyCallFrom describes a tool call (1 id, 2 name, 3 JSON args), status running.
func agyCallFrom(call []byte) *protocol.AgentToolCall {
	id, name, args := pbString(call, 1), pbString(call, 2), pbBytes(call, 3)
	tc := &protocol.AgentToolCall{ID: id, Name: name, Status: protocol.ToolRunning, Kind: protocol.ToolOther, Title: name,
		Input: chat.Redact(chat.TruncateJSON(string(args), 4000))}
	var a struct {
		CommandLine string `json:"CommandLine"`
		Path        string `json:"Path"`
		Query       string `json:"query"`
		Summary     string `json:"toolSummary"`
		Role        string `json:"Role"`
	}
	_ = unmarshal(jsontext.Value(args), &a)
	if a.Summary != "" {
		tc.Title = textutil.EllipsizeBytes(a.Summary, 200)
	}
	switch name {
	case "run_command":
		tc.Kind = protocol.ToolExecute
		if a.CommandLine != "" {
			tc.Title = "Run: " + chat.Redact(textutil.EllipsizeBytes(a.CommandLine, 200))
		}
	case "edit_file", "write_file", "replace_file_content", "multi_replace_file_content":
		tc.Kind = protocol.ToolEdit
		if a.Path != "" {
			tc.Paths, tc.Title = []string{a.Path}, "Edit: "+a.Path
		}
		if link, ok := chat.AgyArtifactLink(name, jsontext.Value(args)); ok {
			tc.Links = chat.MergeLinks(tc.Links, link)
		}
	case "read_file", "view_file":
		tc.Kind = protocol.ToolRead
		if a.Path != "" {
			tc.Paths, tc.Title = []string{a.Path}, "Read: "+a.Path
		}
	case "grep_search", "find_by_name", "list_dir", "codebase_search":
		tc.Kind = protocol.ToolSearch
	case "search_web", "read_url_content":
		tc.Kind = protocol.ToolFetch
		if a.Query != "" {
			tc.Title = "Search: " + textutil.EllipsizeBytes(a.Query, 160)
		}
	case "update_steps":
		tc.Kind = protocol.ToolThink
	case "invoke_subagent":
		tc.Kind = protocol.ToolThink
		if a.Role != "" && a.Summary == "" {
			tc.Title = "Agent: " + textutil.EllipsizeBytes(a.Role, 200)
		}
	}
	return tc
}
