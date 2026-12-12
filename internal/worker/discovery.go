package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"

	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// SessionDiscovery watches ~/.syre/hook-events.jsonl incrementally and performs
// gentle passive process inspection so externally SSH-launched coding agents appear live in Syre.
type SessionDiscovery struct {
	homeDir   string
	emit      func(protocol.ExternalSessionPayload)
	isManaged func(pid int) bool

	// opMu serializes polls and scans (a Run from a just-closed connection may overlap the next).
	opMu sync.Mutex

	mu               sync.Mutex
	hookOffset       int64
	activeExternal   map[string]protocol.ExternalSessionPayload // externalID -> last emitted state
	hookMeta         map[string]hookSessionMeta                 // externalID -> latest hook PID/ancestry/transcript metadata
	passiveAncestors map[string][]int                           // passive externalID -> parent PID chain, nearest first
	cwdCache         map[int]cachedCwd                          // pid -> resolved cwd (passive scan)
	cpuSeen          map[int]cpuMark                            // pid -> CPU time at the last scan
	// procs is the process table the passive scan reads (nil: this machine's).
	procs shells.Source

	// observed reads agents' own session stores (claude's transcripts and live status
	// files); nil when not set up.
	observed *observedSessions
	// sendObserved sends a watched observed session's new events to the hub.
	sendObserved func(protocol.ObservedEvents)

	// resolveCwd and cwdTimeout are per-instance so tests can simulate a slow lsof.
	resolveCwd func(ctx context.Context, pid int) string
	cwdTimeout time.Duration
}

// hookSessionMeta stores process and transcript metadata captured when a hook fired.
type hookSessionMeta struct {
	pid            int
	ancestors      []int
	transcriptPath string
	agentID        string
	agentType      string
}

// cachedCwd remembers a resolved process cwd; comm guards against PID reuse.
type cachedCwd struct {
	comm string
	cwd  string
}

func NewSessionDiscovery(homeDir string, isManaged func(pid int) bool, emit func(protocol.ExternalSessionPayload)) *SessionDiscovery {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	sd := &SessionDiscovery{
		homeDir:          homeDir,
		emit:             emit,
		isManaged:        isManaged,
		activeExternal:   make(map[string]protocol.ExternalSessionPayload),
		hookMeta:         make(map[string]hookSessionMeta),
		passiveAncestors: make(map[string][]int),
		cwdCache:         make(map[int]cachedCwd),
		cpuSeen:          make(map[int]cpuMark),
		resolveCwd:       resolveProcessCwd,
		cwdTimeout:       defaultCwdTimeout,
	}
	// Start tailing from current EOF so historical hook lines from previous days aren't replayed as active.
	if !agentDiscoveryDisabled() {
		if info, err := os.Stat(HookEventsPath(homeDir)); err == nil {
			sd.hookOffset = info.Size()
		}
	}
	return sd
}

// Run polls the local hook inbox every 2s (tiny stat/read) and passive processes every
// 12s, and runs the observed sessions' registry (observedSessions.Run).
// A SessionDiscovery is meant to outlive individual hub connections: run it once per
// connection; the hook-file offset is kept, so events written while disconnected are
// delivered on the next connection, and Resync re-announces known sessions.
func (s *SessionDiscovery) Run(ctx context.Context) {
	if agentDiscoveryDisabled() {
		return
	}
	s.Resync()
	// Pick up hook events written while disconnected, then scan processes right away so
	// already-open local sessions appear as idle/working.
	s.PollHookEvents(ctx)
	if s.observed != nil {
		// The agents' own stores: watched, so this runs when they change (and on a slow
		// safety tick), not on the hook inbox's tick.
		go s.observed.Run(ctx, &s.opMu, s.sendObserved)
	}
	s.ScanPassiveProcesses(ctx)

	hookTicker := time.NewTicker(2 * time.Second)
	procTicker := time.NewTicker(12 * time.Second)
	defer hookTicker.Stop()
	defer procTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-hookTicker.C:
			s.PollHookEvents(ctx)
		case <-procTicker.C:
			s.ScanPassiveProcesses(ctx)
		}
	}
}

// Resync re-emits every session that is not done, so a new hub connection (possibly to a
// restarted hub) learns the current external roster.
func (s *SessionDiscovery) Resync() {
	if agentDiscoveryDisabled() {
		return
	}
	s.mu.Lock()
	var live []protocol.ExternalSessionPayload
	for _, p := range s.activeExternal {
		if p.Status != protocol.ChatStatusDone {
			live = append(live, p)
		}
	}
	s.mu.Unlock()
	if s.emit == nil {
		return
	}
	for _, p := range live {
		s.emit(p)
	}
}

// observedPIDs maps every observed session with a known agent process to it: passive
// ones (pid-<n>) and transcript ones whose agent publishes its PID.
func (s *SessionDiscovery) observedPIDs() map[string]int {
	out := map[string]int{}
	if s.observed != nil {
		out = s.observed.pids()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.activeExternal {
		if p.Status == protocol.ChatStatusDone {
			continue
		}
		if p.Source == protocol.ObservedSourcePassive {
			if pid, err := strconv.Atoi(strings.TrimPrefix(id, "pid-")); err == nil && pid > 0 {
				out[id] = pid
			}
		} else if p.Source == protocol.ObservedSourceHook {
			if meta, ok := s.hookMeta[id]; ok && meta.pid > 0 {
				if _, exists := out[id]; !exists {
					out[id] = meta.pid
				}
			}
		}
	}
	return out
}

// activeObservedCount returns the number of observed sessions currently actively working
// (working, awaiting a decision, or with active background sub-agents).
func (s *SessionDiscovery) activeObservedCount() int {
	active := map[string]bool{}
	if s.observed != nil {
		active = s.observed.activeIDs()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.activeExternal {
		if p.Status == protocol.ChatStatusWorking || p.Status == protocol.ChatStatusAwaitingDecision {
			active[id] = true
		}
	}
	return len(active)
}

// PollObserved reads the agents' session stores once (see observedSessions).
func (s *SessionDiscovery) PollObserved(ctx context.Context) {
	if s.observed == nil || agentDiscoveryDisabled() {
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.observed.Poll(ctx)
	s.observed.pollWatches(ctx, s.sendObserved)
}

// InferObservedIdle takes one inferred-idle observation of the observed rows
// (observedSessions.inferIdle), use reading the shell tracker by row. It runs between the
// discovery passes, never waiting for one: a pass under way skips this observation.
func (s *SessionDiscovery) InferObservedIdle(use func(row string) (shells.AgentUse, bool)) {
	if s.observed == nil || agentDiscoveryDisabled() || !s.opMu.TryLock() {
		return
	}
	defer s.opMu.Unlock()
	s.observed.inferIdle(use, s.sendObserved)
}

// maxHookRead bounds how much of the hook inbox is read per poll.
const maxHookRead = 512 * 1024

// hookOfAnotherMachine reports an event fired on another machine that shares this one's
// inbox (HookEvent.Machine); here is this machine (shells.MachineNS).
func hookOfAnotherMachine(ev HookEvent, here string) bool {
	return ev.Machine != "" && here != "" && ev.Machine != here
}

// PollHookEvents reads any newly appended lines in ~/.syre/hook-events.jsonl and emits external session updates.
func (s *SessionDiscovery) PollHookEvents(ctx context.Context) {
	if agentDiscoveryDisabled() {
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	path := HookEventsPath(s.homeDir)
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	s.mu.Lock()
	if info.Size() < s.hookOffset {
		s.hookOffset = 0
	}
	if info.Size() == s.hookOffset {
		s.mu.Unlock()
		return
	}
	offset := s.hookOffset
	s.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxHookRead))
	if err != nil || len(raw) == 0 {
		return
	}
	// Consume only complete lines: a record still being written (or cut at the read
	// limit) is left for the next poll instead of being lost.
	consumed := completeLinesLen(raw)
	if consumed == 0 {
		if len(raw) < maxHookRead {
			return // partial record; wait for its newline
		}
		consumed = len(raw) // a single line longer than the read window: skip it
		raw = nil
	}
	raw = raw[:min(consumed, len(raw))]

	s.mu.Lock()
	s.hookOffset = offset + int64(consumed)
	s.mu.Unlock()

	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if s.observed != nil {
			if agent, sid := managedHookSession(sc.Bytes()); sid != "" {
				s.observed.MarkManaged(agent, sid)
			}
		}
		ev, payload, ok := parseHookEvent(sc.Text())
		if !ok || hookOfAnotherMachine(ev, shells.MachineNS()) {
			continue
		}
		s.recordHookMeta(payload.ExternalID, ev, payload.Status == protocol.ChatStatusDone)
		if payload.Cwd != "" && payload.Branch == "" {
			if b := gitBranchOf(payload.Cwd); b != "" {
				payload.Branch = b
			}
		}
		s.emitIfChanged(payload)
	}
}

func (s *SessionDiscovery) recordHookMeta(extID string, ev HookEvent, done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if done {
		delete(s.hookMeta, extID)
		return
	}
	if s.hookMeta == nil {
		s.hookMeta = make(map[string]hookSessionMeta)
	}
	meta := s.hookMeta[extID]
	if ev.PID > 0 {
		meta.pid = ev.PID
	}
	if len(ev.Ancestors) > 0 {
		meta.ancestors = append([]int(nil), ev.Ancestors...)
	}
	if ev.TranscriptPath != "" {
		meta.transcriptPath = ev.TranscriptPath
	}
	if ev.AgentID != "" {
		meta.agentID = ev.AgentID
	}
	if ev.AgentType != "" {
		meta.agentType = ev.AgentType
	}
	s.hookMeta[extID] = meta
}

// completeLinesLen returns the length of b up to and including its last '\n' (0 if none).
func completeLinesLen(b []byte) int {
	return bytes.LastIndexByte(b, '\n') + 1
}

// managedHookSession returns the agent and session id of a hook event fired inside a
// syred-managed task ("" otherwise): that session's transcript is not observed either.
func managedHookSession(line []byte) (agent, sessionID string) {
	if !bytes.Contains(line, []byte(`"task_id"`)) {
		return "", ""
	}
	var ev HookEvent
	if json.Unmarshal(line, &ev, protocol.JSONOptions) != nil || ev.TaskID == "" {
		return "", ""
	}
	return strings.ToLower(strings.TrimSpace(ev.Agent)), ev.SessionID
}

// ParseHookEventLine normalizes a JSONL HookEvent line into an ExternalSessionPayload.
func ParseHookEventLine(line string) (protocol.ExternalSessionPayload, bool) {
	_, p, ok := parseHookEvent(line)
	return p, ok
}

func parseHookEvent(line string) (HookEvent, protocol.ExternalSessionPayload, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return HookEvent{}, protocol.ExternalSessionPayload{}, false
	}
	var ev HookEvent
	if err := json.Unmarshal([]byte(line), &ev, protocol.JSONOptions); err != nil || ev.Agent == "" {
		return HookEvent{}, protocol.ExternalSessionPayload{}, false
	}
	if ev.TaskID != "" {
		// Fired inside a syred-managed task: that task is not an external session.
		return HookEvent{}, protocol.ExternalSessionPayload{}, false
	}
	extID := ev.SessionID
	if extID == "" {
		extID = ev.Agent + "-hook"
	}
	status := normalizeHookStatus(ev.Event, ev.NotificationType, ev.Message)
	var changed []string
	if ev.FilePath != "" {
		changed = []string{ev.FilePath}
	}
	tool := ""
	if strings.EqualFold(ev.Event, "PreToolUse") {
		tool = ev.Tool // PostToolUse: the tool finished
	}
	return ev, protocol.ExternalSessionPayload{
		ExternalID:   extID,
		Agent:        strings.ToLower(strings.TrimSpace(ev.Agent)),
		Model:        ev.Model,
		Cwd:          ev.Cwd,
		Status:       status,
		Summary:      ev.Message,
		PendingCall:  ev.PendingCall,
		ChangedFiles: changed,
		Source:       protocol.ObservedSourceHook,
		Tool:         tool,
		Event:        ev.Event,
	}, true
}

func normalizeHookStatus(ev, notificationType, message string) protocol.ChatStatus {
	switch strings.ToLower(strings.TrimSpace(ev)) {
	case "stop", "idle":
		return protocol.ChatStatusIdle
	case "done", "completed", "sessionend":
		return protocol.ChatStatusDone
	case "notification":
		switch strings.ToLower(strings.TrimSpace(notificationType)) {
		case "idle_prompt", "auth_success":
			return protocol.ChatStatusIdle
		case "":
			// Older Claude Code versions (or wrappers) may omit notification_type on the
			// 60-second idle nag ("Claude is waiting for your input"); treat that as idle,
			// not a blocking decision.
			if strings.EqualFold(strings.TrimSpace(message), "Claude is waiting for your input") {
				return protocol.ChatStatusIdle
			}
		}
		return protocol.ChatStatusAwaitingDecision
	case "awaiting_decision", "waiting_input", "permissionrequest":
		return protocol.ChatStatusAwaitingDecision
	case "fail", "failed", "error":
		return protocol.ChatStatusFailed
	default:
		return protocol.ChatStatusWorking
	}
}

// passiveActiveCPUThreshold is the %CPU threshold above which a passively discovered
// coding agent process is considered "working" rather than "idle". Only for agents with
// no structured source (no session records Syre reads): the fallback.
const passiveActiveCPUThreshold = 5.0

// defaultCwdTimeout bounds one process's cwd lookup, so one slow lsof (common on macOS)
// cannot starve the rest of the scan.
const defaultCwdTimeout = 1500 * time.Millisecond

type psEntry struct {
	pid, ppid int
	pcpu      float64
	comm      string
	// agent is the agent the process runs, when the scan already matched it (by argv).
	agent string
	// checked is true when ScanPassiveProcesses already classified this entry with argv,
	// so scanProcessList must not fall back to a comm-only lookup (which would undo an
	// argv-based exclusion like Claude Desktop or codex app-server).
	checked bool
}

// cpuMark is a process's CPU time at a scan, to turn the next one into a percentage.
type cpuMark struct {
	start time.Time
	cpu   time.Duration
	at    time.Time
}

// managedOrDescendant reports whether pid, or any of its ancestors, is a syred-managed
// task process (an agent's own helper processes are covered by the managed task).
func (s *SessionDiscovery) managedOrDescendant(pid int, parent map[int]int) bool {
	if s.isManaged == nil {
		return false
	}
	for i := 0; i < 64 && pid > 1; i++ {
		if s.isManaged(pid) {
			return true
		}
		next, ok := parent[pid]
		if !ok || next == pid {
			return false
		}
		pid = next
	}
	return false
}

// ScanPassiveProcesses gently inspects running user agent processes not managed by syred.
func (s *SessionDiscovery) ScanPassiveProcesses(ctx context.Context) {
	if agentDiscoveryDisabled() {
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	src := s.procs
	if src == nil {
		src = shells.OSSource()
	}
	list, err := src.Snapshot()
	if err != nil {
		// Without a process list we cannot tell who exited: keep the current roster.
		return
	}
	now := time.Now()
	var entries []psEntry
	for _, p := range list {
		if p.Zombie || p.PID <= 1 {
			continue
		}
		e := psEntry{pid: p.PID, ppid: p.PPID, comm: p.Name, checked: true}
		if agent := ownership.AgentOf(p.Name, func() []string { return src.Argv(p.PID) }); agent != "" {
			// Only agent processes need their start and CPU (costly per process on Windows).
			src.Details(&p)
			e.agent = agent
			e.pcpu = s.cpuPercent(p, now)
		}
		entries = append(entries, e)
	}
	s.scanProcessList(ctx, entries)
}

// cpuPercent is p's CPU use since the previous scan (0 on first sight or when unknown).
func (s *SessionDiscovery) cpuPercent(p shells.Proc, now time.Time) float64 {
	if !p.CPUKnown {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.cpuSeen[p.PID]
	s.cpuSeen[p.PID] = cpuMark{start: p.Start, cpu: p.CPU, at: now}
	if !ok || !prev.start.Equal(p.Start) || p.CPU < prev.cpu || !now.After(prev.at) {
		return 0
	}
	return 100 * float64(p.CPU-prev.cpu) / float64(now.Sub(prev.at))
}

// scanProcessList reports the unmanaged agent processes in procs as passive sessions
// and marks those that exited, and hook sessions whose process ended, done.
func (s *SessionDiscovery) scanProcessList(ctx context.Context, procs []psEntry) {
	if agentDiscoveryDisabled() {
		return
	}
	sc := &passiveScan{s: s, sourced: map[string]bool{}}
	// Agents with a structured source (their own session records) are left to it: their
	// status comes from the records, never from CPU (SYR-HBQ5G).
	if s.observed != nil {
		sc.sourced = s.observed.sourcedAgents()
	}
	sc.hookCovered = s.trackedPairs()
	sc.parent, sc.allLivePIDs = processTree(procs)

	sc.seenNow = make(map[string]bool)
	sc.livePIDs = make(map[int]bool)
	selfPID := os.Getpid()
	for _, p := range procs {
		if p.pid <= 1 || p.pid == selfPID {
			continue
		}
		sc.process(ctx, p)
	}
	sc.finish()
}

// passiveScan is one scanProcessList pass: the agents left to their own records, the
// (agent, cwd) pairs hooks and transcripts track, the process tree, and what this pass
// saw alive.
type passiveScan struct {
	s           *SessionDiscovery
	sourced     map[string]bool
	hookCovered map[string]bool
	parent      map[int]int
	allLivePIDs map[int]bool
	seenNow     map[string]bool
	livePIDs    map[int]bool
}

// trackedPairs snapshots the active hook- and transcript-tracked (agent, cwd) pairs so
// passive discovery never duplicates them.
func (s *SessionDiscovery) trackedPairs() map[string]bool {
	s.mu.Lock()
	hookCovered := make(map[string]bool)
	for _, prev := range s.activeExternal {
		if (prev.Source == protocol.ObservedSourceHook || prev.Source == protocol.ObservedSourceTranscript) && prev.Status != protocol.ChatStatusDone && prev.Cwd != "" {
			hookCovered[prev.Agent+"|"+filepath.Clean(prev.Cwd)] = true
		}
	}
	s.mu.Unlock()
	return hookCovered
}

// processTree maps each process to its parent, and lists the live PIDs above 1.
func processTree(procs []psEntry) (map[int]int, map[int]bool) {
	parent := make(map[int]int, len(procs))
	allLivePIDs := make(map[int]bool, len(procs))
	for _, p := range procs {
		parent[p.pid] = p.ppid
		if p.pid > 1 {
			allLivePIDs[p.pid] = true
		}
	}
	return parent, allLivePIDs
}

// process reports p as a passive session when it is an unmanaged agent process no
// structured source, hook or transcript already covers.
func (sc *passiveScan) process(ctx context.Context, p psEntry) {
	s := sc.s
	agent := p.agent
	if !p.checked && agent == "" {
		agent = ownership.AgentOf(p.comm, func() []string { return nil })
	}
	if agent == "" || sc.sourced[agent] {
		return
	}
	if s.managedOrDescendant(p.pid, sc.parent) {
		return
	}
	sc.livePIDs[p.pid] = true
	extID := fmt.Sprintf("pid-%d", p.pid)

	cwd := s.cachedProcessCwd(ctx, p)
	if cwd == "" {
		// Unresolved (slow/failed lsof): the process is still running, so a session we
		// already know stays present instead of flickering to done.
		s.mu.Lock()
		_, known := s.activeExternal[extID]
		s.mu.Unlock()
		if known {
			sc.seenNow[extID] = true
		}
		return
	}
	if sc.hookCovered[agent+"|"+filepath.Clean(cwd)] {
		return
	}
	sc.seenNow[extID] = true

	status := protocol.ChatStatusIdle
	if p.pcpu >= passiveActiveCPUThreshold {
		status = protocol.ChatStatusWorking
	}

	branch := gitBranchOf(cwd)
	s.mu.Lock()
	if s.passiveAncestors == nil {
		s.passiveAncestors = make(map[string][]int)
	}
	s.passiveAncestors[extID] = ancestorChain(p.pid, sc.parent)
	s.mu.Unlock()
	s.emitIfChanged(protocol.ExternalSessionPayload{
		ExternalID: extID,
		Agent:      agent,
		Cwd:        cwd,
		Branch:     branch,
		Status:     status,
		Source:     protocol.ObservedSourcePassive,
	})
}

// finish drops the caches of exited processes, forgets sessions already reported done,
// and reports done for passive sessions not seen this pass and hook sessions whose
// process exited.
func (sc *passiveScan) finish() {
	s := sc.s
	// Mark previously discovered passive PIDs that have exited as "done".
	s.mu.Lock()
	for pid := range s.cwdCache {
		if !sc.livePIDs[pid] {
			delete(s.cwdCache, pid)
		}
	}
	for pid := range s.cpuSeen {
		if !sc.livePIDs[pid] {
			delete(s.cpuSeen, pid)
		}
	}
	var finished []protocol.ExternalSessionPayload
	for id, prev := range s.activeExternal {
		if prev.Status == protocol.ChatStatusDone {
			// Its end was reported at an earlier pass and nothing reads a done row, so
			// it is forgotten: the roster holds live sessions, not every PID ever seen.
			delete(s.activeExternal, id)
			continue
		}
		if prev.Source == protocol.ObservedSourcePassive && !sc.seenNow[id] {
			prev.Status = protocol.ChatStatusDone
			s.activeExternal[id] = prev
			delete(s.passiveAncestors, id)
			finished = append(finished, prev)
		} else if prev.Source == protocol.ObservedSourceHook {
			if meta, ok := s.hookMeta[id]; ok && meta.pid > 0 && !sc.allLivePIDs[meta.pid] {
				prev.Status = protocol.ChatStatusDone
				s.activeExternal[id] = prev
				delete(s.hookMeta, id)
				finished = append(finished, prev)
			}
		}
	}
	s.mu.Unlock()
	for _, fin := range finished {
		if s.emit != nil {
			s.emit(fin)
		}
	}
}

// cachedProcessCwd is a process's cwd, resolved (with its own timeout) once per process
// and cached by PID, guarded by comm against PID reuse: an agent keeps the folder it was
// started in, and resolving costs an lsof on macOS and a PEB read on Windows. Entries
// of processes that exited are dropped by scanProcessList.
func (s *SessionDiscovery) cachedProcessCwd(ctx context.Context, p psEntry) string {
	s.mu.Lock()
	c, ok := s.cwdCache[p.pid]
	s.mu.Unlock()
	if ok && c.comm == p.comm {
		return c.cwd
	}
	cctx, cancel := context.WithTimeout(ctx, s.cwdTimeout)
	cwd := s.resolveCwd(cctx, p.pid)
	cancel()
	if cwd != "" {
		s.mu.Lock()
		s.cwdCache[p.pid] = cachedCwd{comm: p.comm, cwd: cwd}
		s.mu.Unlock()
	}
	return cwd
}

// ancestorChain walks parent from pid upward (nearest first, up to 64 hops).
func ancestorChain(pid int, parent map[int]int) []int {
	var out []int
	cur := pid
	for range 64 {
		ppid, ok := parent[cur]
		if !ok || ppid <= 0 || ppid == cur {
			break
		}
		out = append(out, ppid)
		cur = ppid
	}
	return out
}

// nested reports a hook or process-scan session whose agent runs under another
// session's agent (walking p's process ancestors against every known session's process,
// across agents): it is a node of that session's tree, never a row of its own. A
// transcript-observed row is never nested (ownership.Rows already decided).
func (s *SessionDiscovery) nested(p protocol.ExternalSessionPayload) bool {
	var anc []int
	s.mu.Lock()
	switch p.Source {
	case protocol.ObservedSourceHook:
		if meta, ok := s.hookMeta[p.ExternalID]; ok {
			anc = append([]int(nil), meta.ancestors...)
		}
	case protocol.ObservedSourcePassive:
		anc = append([]int(nil), s.passiveAncestors[p.ExternalID]...)
	case protocol.ObservedSourceTranscript:
		// Never nested (above).
	}
	s.mu.Unlock()
	if len(anc) == 0 {
		return false
	}
	pids := map[int]bool{}
	for extID, pid := range s.observedPIDs() {
		if pid > 0 && extID != p.ExternalID {
			pids[pid] = true
		}
	}
	for _, a := range anc {
		if pids[a] {
			return true
		}
	}
	return false
}

func (s *SessionDiscovery) emitIfChanged(p protocol.ExternalSessionPayload) {
	if s.nested(p) {
		s.mu.Lock()
		prev, exists := s.activeExternal[p.ExternalID]
		delete(s.activeExternal, p.ExternalID)
		s.mu.Unlock()
		if exists && prev.Status != "done" && s.emit != nil {
			// Reported as a row before its root was known: that row ends.
			prev.Status, prev.Tool = "done", ""
			s.emit(prev)
		}
		return
	}
	s.mu.Lock()
	prev, exists := s.activeExternal[p.ExternalID]
	changed := !exists || prev.Status != p.Status || prev.Tool != p.Tool || prev.Event != p.Event || prev.Cwd != p.Cwd || prev.Branch != p.Branch || prev.Model != p.Model || prev.Waiting != p.Waiting || len(p.ChangedFiles) > 0 || (p.Title != "" && p.Title != prev.Title) || (p.Summary != "" && p.Summary != prev.Summary) || (p.Settlement != "" && p.Settlement != prev.Settlement)
	if changed {
		s.activeExternal[p.ExternalID] = p
	}
	s.mu.Unlock()
	if changed && s.emit != nil {
		s.emit(p)
	}
}

func resolveProcessCwd(ctx context.Context, pid int) string {
	if runtime.GOOS == "linux" {
		if p, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil {
			return p
		}
		return ""
	}
	if runtime.GOOS == "windows" {
		return processCwd(pid)
	}
	if runtime.GOOS == "darwin" {
		out, err := executil.Probe(ctx, 2*time.Second, "lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
		if err != nil {
			return ""
		}
		sc := bufio.NewScanner(bytes.NewReader(out))
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "n/") {
				return strings.TrimPrefix(line, "n")
			}
		}
	}
	return ""
}

// gitBranchOf is the branch checked out in the repository holding dir, as git
// rev-parse --abbrev-ref HEAD prints it ("HEAD" when detached; "" outside a repository),
// read from .git/HEAD without running git: discovery asks it for every hook event and
// observed process.
func gitBranchOf(dir string) string {
	if dir == "" {
		return ""
	}
	for d := filepath.Clean(dir); ; {
		if head := gitHeadFile(d); head != "" {
			raw, err := os.ReadFile(head)
			if err != nil {
				return ""
			}
			ref, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref:")
			if !ok {
				return "HEAD" // detached
			}
			return strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// gitHeadFile is the HEAD file of the repository whose top is dir ("" when dir has no
// .git): .git/HEAD, or for a linked worktree or submodule (.git a file naming its git
// dir) that git dir's HEAD.
func gitHeadFile(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return filepath.Join(dotGit, "HEAD")
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return ""
	}
	gitDir = filepath.FromSlash(strings.TrimSpace(gitDir))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	return filepath.Join(gitDir, "HEAD")
}
