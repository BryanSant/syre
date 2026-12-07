package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// Observed sessions without a live agent process (no sessions/<pid>.json: an older
// CLI, or one that died) get their status from the records alone, which can't tell a
// finished session from one waiting at its prompt: a turn that stopped writing for
// observedStaleWorking is shown idle, and an idle one is done after observedDoneAfter.
const (
	observedStaleWorking = 10 * time.Minute
	observedDoneAfter    = 30 * time.Minute
	// observedLookback is how far back discovery looks after a start: a session with no
	// live process last written earlier is history.
	observedLookback = time.Hour
	// observedRecentEdit bounds which edits count as changed files: a first read of a
	// long transcript doesn't report every file it ever edited.
	observedRecentEdit = 10 * time.Minute
	// maxPendingEdits bounds the edit calls remembered per session.
	maxPendingEdits = 256
)

// observedSessions reads agents' own session stores (internal/worker/observe) and
// reports each session found as an external session: status, tool, model, title and
// changed files, keyed by the agent's session id (the id claude's hooks report too).
type observedSessions struct {
	reg     *observe.Registry
	managed *observe.ManagedSet
	emit    func(protocol.ExternalSessionPayload)
	now     func() time.Time
	sources []observe.Source
	// claudeDirs lists claude's config dirs (sourcedAgents: claude has a source when any
	// exists).
	claudeDirs  func() []observe.ClaudeDir
	codexDirs   func() []observe.CodexDir
	grokDirs    func() []observe.GrokDir
	copilotDirs func() []observe.CopilotDir
	agyDirs     func() []observe.AgyDir
	museDirs    func() []observe.MuseDir

	mu sync.Mutex
	st map[string]*observedState // by Session.Key
	// ended remembers sessions reported done, so records written after the end (an
	// agent's shutdown hooks) don't bring them back; a new prompt does.
	ended   map[string]time.Time
	known   map[string]observe.Session // by session id, for transcripts
	watches map[string]*transcriptWatch
	// jobs are observed sessions' background shells and sub-agents, by session id.
	jobs map[string]*sessionJobs
}

type observedState struct {
	p         protocol.ExternalSessionPayload
	recStatus protocol.ChatStatus // status from the records
	titled    bool                // Title is the agent's title, not a prompt
	// hadWork is set once a prompt, reply, tool call, turn end, title or busy status is
	// seen (or an earlier run reported the session): until then an idle session is ready.
	hadWork   bool
	live      bool      // a live process publishes the status
	pid       int       // its process, when known
	ancestors []int     // parent PID chain, nearest first
	lastWrite time.Time // the transcript's mtime
	emitted   bool
	// recWaiting is what an awaiting_decision status from the records waits for (its Text).
	recWaiting string
	// lastMessage is the latest top-level assistant message in the current turn,
	// used to populate Settlement when the session reaches idle/done.
	lastMessage string
	// edits are the paths of edit tool calls still running, by tool call id: a result
	// read in a later pass than its call carries no input.
	edits map[string][]string
}

// observedConfig wires observedSessions into a daemon.
type observedConfig struct {
	ClaudeDirs  func() []observe.ClaudeDir
	CodexDirs   func() []observe.CodexDir
	GrokDirs    func() []observe.GrokDir
	CopilotDirs func() []observe.CopilotDir
	AgyDirs     func() []observe.AgyDir
	MuseDirs    func() []observe.MuseDir
	Procs       observe.CodexProcs
	// Fresh snapshots processes and lists transcripts on every poll (tests).
	Fresh bool
	// IsManaged reports a process Syre runs (a task's agent, syred itself).
	IsManaged func(pid int) bool
	// MayManage reports whether Syre runs an agent now (observe.Config.MayManage).
	MayManage func() bool
	// Probing and ProbedAt tell when Syre probes an agent's CLI (observe.Config).
	Probing     func(agent string) bool
	ProbedAt    func(agent string, t time.Time) bool
	OffsetsPath string
	Logger      *slog.Logger
	// Grace overrides observe.DefaultGrace (tests).
	Grace time.Duration
	Now   func() time.Time
}

func newObservedSessions(cfg observedConfig, emit func(protocol.ExternalSessionPayload)) *observedSessions {
	o := &observedSessions{managed: &observe.ManagedSet{}, emit: emit, now: cfg.Now, st: map[string]*observedState{}}
	if o.now == nil {
		o.now = time.Now
	}
	isManaged := cfg.IsManaged
	if isManaged == nil {
		isManaged = func(int) bool { return false }
	}
	if !cfg.Fresh {
		// One process listing per discovery pass, shared by the sources.
		cfg.Procs = observe.SharedProcs(cfg.Procs, 50*time.Millisecond)
	}
	claude := &observe.ClaudeSource{Dirs: cfg.ClaudeDirs, Procs: cfg.Procs}
	if cfg.Fresh {
		claude.ProcTTL, claude.ListEvery = -1, -1
	}
	procCwd := func(pid int) string {
		ctx, cancel := context.WithTimeout(context.Background(), defaultCwdTimeout)
		defer cancel()
		return resolveProcessCwd(ctx, pid)
	}
	codex := &observe.CodexSource{Dirs: cfg.CodexDirs, Procs: cfg.Procs, OpenFiles: processOpenFiles, Cwd: procCwd}
	grok := &observe.GrokSource{Dirs: cfg.GrokDirs, Procs: cfg.Procs, OpenFiles: processOpenFiles, Cwd: procCwd}
	if cfg.Fresh {
		codex.ProcTTL, codex.ListEvery = -1, -1
		grok.ProcTTL, grok.ListEvery = -1, -1
	}
	copilot := &observe.CopilotSource{Dirs: cfg.CopilotDirs, Procs: cfg.Procs}
	agy := &observe.AgySource{Dirs: cfg.AgyDirs, Procs: cfg.Procs, OpenFiles: processOpenFiles, Cwd: procCwd, ProbeDir: chat.IsProbeDir}
	muse := &observe.MuseSource{Dirs: cfg.MuseDirs, Procs: cfg.Procs, OpenFiles: processOpenFiles, Cwd: procCwd}
	if cfg.Fresh {
		copilot.ProcTTL, agy.ProcTTL = -1, -1
		muse.ProcTTL, muse.ListEvery = -1, -1
	}
	o.sources = []observe.Source{claude, codex, grok, copilot, agy, muse}
	o.claudeDirs, o.codexDirs, o.grokDirs, o.copilotDirs = cfg.ClaudeDirs, cfg.CodexDirs, cfg.GrokDirs, cfg.CopilotDirs
	o.agyDirs, o.museDirs = cfg.AgyDirs, cfg.MuseDirs
	o.reg = observe.New(observe.Config{
		Sources: o.sources,
		Managed: func(s observe.Session) bool {
			if o.managed.Has(s) {
				return true
			}
			if s.Cwd != "" && chat.IsProbeDir(s.Cwd) {
				return true // a session syred's own capability probe opened
			}
			if s.PID > 0 && isManaged(s.PID) {
				return true
			}
			for _, a := range s.Ancestors {
				if isManaged(a) {
					return true
				}
			}
			return false
		},
		MayManage:   cfg.MayManage,
		Probing:     cfg.Probing,
		ProbedAt:    cfg.ProbedAt,
		Emit:        o.handle,
		OffsetsPath: cfg.OffsetsPath,
		Grace:       cfg.Grace,
		Lookback:    observedLookback,
		Now:         cfg.Now,
		Logger:      cfg.Logger,
	})
	return o
}

// sourcedAgents lists the agents whose sessions this machine reads from their own
// records: the process scan leaves those agents alone.
func (o *observedSessions) sourcedAgents() map[string]bool {
	out := map[string]bool{}
	if o.claudeDirs != nil && len(o.claudeDirs()) > 0 {
		out["claude"] = true
	}
	if o.codexDirs != nil && len(o.codexDirs()) > 0 {
		out["codex"] = true
	}
	if o.grokDirs != nil && len(o.grokDirs()) > 0 {
		out["grok"] = true
	}
	if o.copilotDirs != nil && len(o.copilotDirs()) > 0 {
		out["copilot"] = true
	}
	if o.agyDirs != nil && len(o.agyDirs()) > 0 {
		out["agy"] = true
	}
	if o.museDirs != nil && len(o.museDirs()) > 0 {
		out["muse"] = true
	}
	return out
}

// MarkManaged records an agent session id Syre runs (a chat's session_ready, a hook
// fired inside a managed task): it is never reported, and withdrawn if it already was.
func (o *observedSessions) MarkManaged(agent, sessionID string) {
	o.managed.Mark(agent, sessionID)
}

// UnmarkManaged releases an agent session id so the observe pipeline will report it again
// if another client resumes it (SYR-HY0DX).
func (o *observedSessions) UnmarkManaged(agent, sessionID string) {
	o.managed.Unmark(agent, sessionID)
	if sessionID == "" {
		return
	}
	o.mu.Lock()
	for k := range o.ended {
		if k == sessionID || strings.HasSuffix(k, ":"+sessionID) || strings.HasSuffix(k, "/"+sessionID) {
			delete(o.ended, k)
		}
	}
	o.mu.Unlock()
}

// Poll runs one discovery and read pass, then ages sessions without a live process.
func (o *observedSessions) Poll(ctx context.Context) {
	o.reg.Poll(ctx)
	o.sweep()
}

// Run runs the registry until ctx ends (observe.Registry.Run: passes when the agents'
// stores change, not on a fixed tick). Each pass holds mu, ages sessions without a live
// process and sends new events of transcripts being viewed; passes keep coming every
// poll interval while one is.
func (o *observedSessions) Run(ctx context.Context, mu sync.Locker, send func(protocol.ObservedEvents)) {
	o.reg.Run(ctx, func(pass func()) bool {
		mu.Lock()
		defer mu.Unlock()
		pass()
		o.sweep()
		o.pollWatches(ctx, send)
		o.mu.Lock()
		defer o.mu.Unlock()
		return len(o.watches) > 0
	})
}

func (o *observedSessions) handle(u observe.Update) {
	s := u.Session
	if u.Kind == observe.UpdateEvents {
		o.remember(s)
	}
	key := s.Key()
	now := o.now()
	o.mu.Lock()
	st := o.st[key]
	needsHydrate := u.Kind == observe.UpdateEvents && st == nil && u.Carried && s.Live() && o.jobs[s.ID] == nil
	o.mu.Unlock()
	if needsHydrate {
		o.hydrateJobs(context.Background(), s)
	}
	o.mu.Lock()
	st = o.st[key]
	if u.Kind == observe.UpdateRetract {
		delete(o.st, key)
		o.mu.Unlock()
		if st != nil && st.emitted {
			p := st.p
			p.Status, p.Tool, p.ChangedFiles, p.Activity = protocol.ChatStatusDone, "", nil, protocol.ActivityNone
			o.emit(p)
		}
		return
	}
	if st == nil {
		if _, ok := o.ended[key]; ok {
			if !resumed(u.Events) {
				o.mu.Unlock()
				return
			}
			delete(o.ended, key)
		} else if u.Carried && !s.Live() && !resumed(u.Events) {
			// Reported by an earlier run, no process holds it now and nothing new was
			// written: it ended then, or while syred was down (the hub ended it on our
			// hello). Only a new prompt brings it back.
			o.markEnded(key, now)
			o.mu.Unlock()
			return
		}
		account := s.Account
		if account == "" {
			account = s.Agent
		}
		st = &observedState{
			hadWork: u.Carried,
			p:       protocol.ExternalSessionPayload{ExternalID: s.ID, Agent: s.Agent, Account: account, Source: "transcript", HasTranscript: s.Path != ""},
		}
		o.st[key] = st
	}
	p := &st.p
	if s.Path != "" {
		p.HasTranscript = true
	}
	p.ChangedFiles = nil
	if s.Cwd != "" && s.Cwd != p.Cwd {
		p.Cwd = s.Cwd
		p.Branch = quickGitBranch(context.Background(), s.Cwd)
	}
	if s.Model != "" {
		p.Model = s.Model
	}
	if s.Client != "" {
		p.Client = s.Client
	}
	if title := firstLine(s.Title, 160); title != "" && !isObservedPlaceholderTitle(title) {
		p.Title, st.titled, st.hadWork = title, true, true
	}
	for _, ev := range u.Events {
		if ev.Model != "" {
			p.Model = ev.Model
		}
		switch ev.Kind {
		case protocol.EventStatus:
			st.recStatus, st.recWaiting = ev.Status, ev.Text
			if ev.Status == protocol.ChatStatusWorking || ev.Status == protocol.ChatStatusAwaitingDecision {
				st.hadWork = true
			}
		case protocol.EventTitle:
			if title := firstLine(ev.Text, 160); title != "" && !isObservedPlaceholderTitle(title) {
				p.Title, st.titled, st.hadWork = title, true, true
			}
		case protocol.EventUserMessage:
			st.hadWork = true
			st.lastMessage = ""
			if !st.titled && (p.Title == "" || isObservedPlaceholderTitle(p.Title)) {
				p.Title = firstLine(ev.Text, 160)
			}
		case protocol.EventMessage:
			st.hadWork = true
			if ev.ParentToolCallID == "" && strings.TrimSpace(ev.Text) != "" {
				st.lastMessage = ev.Text
			}
		case protocol.EventTurnEnd:
			st.hadWork = true
		case protocol.EventToolCall:
			st.hadWork = true
			tc := ev.ToolCall
			if tc.Status == protocol.ToolRunning {
				p.Tool = tc.Name
				if tc.Kind == protocol.ToolEdit && len(tc.Paths) > 0 && len(st.edits) < maxPendingEdits {
					if st.edits == nil {
						st.edits = map[string][]string{}
					}
					st.edits[tc.ID] = tc.Paths
				}
				continue
			}
			p.Tool = ""
			paths, ok := st.edits[tc.ID]
			delete(st.edits, tc.ID)
			if ok && tc.Status == protocol.ToolCompleted && now.Sub(ev.At) < observedRecentEdit {
				p.ChangedFiles = append(p.ChangedFiles, paths...)
			}
		case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventThoughtDelta,
			protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
			protocol.EventError, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote:
		}
	}
	st.live = s.Live()
	st.pid = s.PID
	if len(s.Ancestors) > 0 {
		st.ancestors = append([]int(nil), s.Ancestors...)
	}
	o.applyJobEvents(s, u.Events)
	st.lastWrite = s.ModTime
	switch {
	case s.Status != "":
		p.Status = s.Status
	case st.recStatus != "":
		p.Status = st.recStatus
	default:
		p.Status = protocol.ChatStatusIdle
	}
	p.Waiting = ""
	switch {
	case p.Status != protocol.ChatStatusAwaitingDecision:
	case s.Status != "":
		p.Waiting = s.Waiting
	default:
		p.Waiting = st.recWaiting
	}
	if p.Status == protocol.ChatStatusWorking || p.Status == protocol.ChatStatusAwaitingDecision {
		st.hadWork = true
	}
	if p.Status != protocol.ChatStatusWorking {
		p.Tool = ""
	}
	if !st.live {
		p.Status = recordStatusAt(p.Status, st.lastWrite, now)
	}
	if p.Status == protocol.ChatStatusIdle && !st.hadWork {
		// Just started, or a new conversation after /clear: the Work Queue shows a ready
		// "New session" row, not a finished one.
		p.Status = protocol.ChatStatusReady
	}
	if p.Status == protocol.ChatStatusIdle || p.Status == protocol.ChatStatusDone {
		p.Settlement = protocol.ExtractLastParagraph(st.lastMessage, protocol.MaxSettlementRunes)
	} else {
		p.Settlement = ""
	}
	out := *p
	out.Activity = protocol.ActivityNone
	if resumed(u.Events) {
		out.Activity = protocol.ActivityNew
	}
	done := out.Status == protocol.ChatStatusDone
	if done {
		delete(o.st, key)
		o.markEnded(key, now)
	}
	// A session first seen already finished is history: nothing to show.
	quiet := !st.emitted && done
	st.emitted = true
	o.mu.Unlock()
	if !quiet {
		o.emit(out)
	}
}

// SessionPath locates an agent session's on-disk transcript/database path by agent and
// session id (used by managed chats to read on-disk sub-agent transcripts via
// observe.ReadSubagent). Returns "" when no matching file exists.
func (o *observedSessions) SessionPath(agent, sessionID, cwd string) string {
	if sessionID == "" || strings.ContainsAny(sessionID, `/\`) {
		return ""
	}
	o.mu.Lock()
	if s, ok := o.known[sessionID]; ok && s.Agent == agent && s.Path != "" {
		o.mu.Unlock()
		return s.Path
	}
	o.mu.Unlock()
	switch agent {
	case "claude":
		if o.claudeDirs == nil {
			return ""
		}
		for _, d := range o.claudeDirs() {
			if d.Dir == "" {
				continue
			}
			if m, _ := filepath.Glob(filepath.Join(d.Dir, "projects", "*", sessionID+".jsonl")); len(m) > 0 {
				return m[0]
			}
		}
	case "codex":
		if o.codexDirs == nil {
			return ""
		}
		for _, d := range o.codexDirs() {
			if d.Dir == "" {
				continue
			}
			if m, _ := filepath.Glob(filepath.Join(d.Dir, "sessions", "*", "*", "*", "rollout-*-"+sessionID+".jsonl")); len(m) > 0 {
				return m[0]
			}
		}
	case "copilot":
		if o.copilotDirs == nil {
			return ""
		}
		for _, d := range o.copilotDirs() {
			if d.Dir == "" {
				continue
			}
			p := filepath.Join(d.Dir, "session-state", sessionID, "events.jsonl")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	case "grok":
		if o.grokDirs == nil {
			return ""
		}
		for _, d := range o.grokDirs() {
			if d.Dir == "" {
				continue
			}
			sp := filepath.Join(d.Dir, "agent-host", "sessions", sessionID, "session.sqlite")
			if _, err := os.Stat(sp); err == nil {
				return sp
			}
			if cwd != "" {
				up := filepath.Join(d.Dir, "sessions", chat.GrokCwdDir(cwd), sessionID, "updates.jsonl")
				if _, err := os.Stat(up); err == nil {
					return up
				}
			}
			if m, _ := filepath.Glob(filepath.Join(d.Dir, "sessions", "*", sessionID, "updates.jsonl")); len(m) > 0 {
				return m[0]
			}
		}
	case "agy":
		if o.agyDirs == nil {
			return ""
		}
		for _, d := range o.agyDirs() {
			if d.Dir == "" {
				continue
			}
			p := filepath.Join(d.Dir, "conversations", sessionID+".db")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

// markEnded remembers a session that ended (o.mu held). Entries older than the
// observed lookback are dropped: the registry has forgotten those sessions too.
func (o *observedSessions) markEnded(key string, now time.Time) {
	if o.ended == nil {
		o.ended = map[string]time.Time{}
	}
	o.ended[key] = now
	if len(o.ended) > 256 {
		for k, at := range o.ended {
			if now.Sub(at) > observedLookback {
				delete(o.ended, k)
			}
		}
	}
}

// resumed reports events that start new work in an ended session: a prompt, or the
// agent working again.
func resumed(evs []protocol.AgentChatEvent) bool {
	for _, ev := range evs {
		if ev.Kind == protocol.EventUserMessage || ev.Kind == protocol.EventStatus && ev.Status == protocol.ChatStatusWorking {
			return true
		}
	}
	return false
}

// pids maps each observed session with a known process to it (external id → PID).
func (o *observedSessions) pids() map[string]int {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[string]int{}
	for _, st := range o.st {
		if st.live && st.pid > 0 {
			out[st.p.ExternalID] = st.pid
		}
	}
	return out
}

// ancestorsOf returns the recorded parent PID chain (nearest first) for extID.
func (o *observedSessions) ancestorsOf(extID string) []int {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, st := range o.st {
		if st.p.ExternalID == extID && len(st.ancestors) > 0 {
			return append([]int(nil), st.ancestors...)
		}
	}
	return nil
}

// hasTranscript reports whether o knows a readable transcript file for extID.
func (o *observedSessions) hasTranscript(extID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	s, ok := o.known[extID]
	return ok && s.Path != ""
}

// recordStatusAt ages a status that comes from the records alone.
func recordStatusAt(status protocol.ChatStatus, lastWrite, now time.Time) protocol.ChatStatus {
	if lastWrite.IsZero() || status == protocol.ChatStatusDone {
		return status
	}
	idleFor := now.Sub(lastWrite)
	switch {
	case idleFor > observedDoneAfter:
		return protocol.ChatStatusDone
	case status == protocol.ChatStatusWorking && idleFor > observedStaleWorking:
		return protocol.ChatStatusIdle
	}
	return status
}

// sweep re-ages the sessions without a live process; nothing is read.
func (o *observedSessions) sweep() {
	now := o.now()
	var out []protocol.ExternalSessionPayload
	o.mu.Lock()
	for key, st := range o.st {
		if st.live {
			continue
		}
		status := recordStatusAt(st.p.Status, st.lastWrite, now)
		if status == st.p.Status {
			continue
		}
		st.p.Status, st.p.Tool, st.p.ChangedFiles, st.p.Activity = status, "", nil, protocol.ActivityNone
		if status == protocol.ChatStatusDone {
			delete(o.st, key)
			o.markEnded(key, now)
		}
		if st.emitted {
			out = append(out, st.p)
		}
	}
	o.mu.Unlock()
	for _, p := range out {
		o.emit(p)
	}
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return chat.Truncate(s, max)
}

// observedClaudeDirs is replaced by tests so daemons under test never read the
// developer's real claude sessions.
var observedClaudeDirs = claudeConfigDirs

// claudeConfigDirs lists the host's claude config dirs (host observation, independent of
// the credential vault): syred's own CLAUDE_CONFIG_DIR, if set, ~/.claude, where a claude
// started in a plain terminal keeps its sessions, and any ~/.claude<N> with sessions in it.
func claudeConfigDirs() []observe.ClaudeDir {
	home, _ := os.UserHomeDir()
	var out []observe.ClaudeDir
	seen := map[string]bool{}
	add := func(account, dir string) {
		if dir == "" {
			return
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] {
			return
		}
		seen[dir] = true
		out = append(out, observe.ClaudeDir{Account: account, Dir: dir})
	}
	add("", os.Getenv("CLAUDE_CONFIG_DIR"))
	if home != "" {
		add("", filepath.Join(home, ".claude"))
		// ~/.claude2 and the like: logins kept apart by hand, named after the dir.
		matches, _ := filepath.Glob(filepath.Join(home, ".claude[0-9]*"))
		for _, m := range matches {
			name := filepath.Base(m)[1:]
			if strings.Trim(name[len("claude"):], "0123456789") == "" && dirExists(filepath.Join(m, "projects")) {
				add(name, m)
			}
		}
	}
	return out
}

// observedCodexDirs is replaced by tests, as observedClaudeDirs.
var observedCodexDirs = codexHomes

// codexHomes lists the host's codex homes with sessions in it: syred's own CODEX_HOME,
// ~/.codex, and any ~/.codex<N>.
func codexHomes() []observe.CodexDir {
	home, _ := os.UserHomeDir()
	var out []observe.CodexDir
	seen := map[string]bool{}
	add := func(account, dir string) {
		if dir == "" {
			return
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] || !dirExists(filepath.Join(dir, "sessions")) && !dirExists(filepath.Join(dir, "agent-host", "sessions")) {
			return
		}
		seen[dir] = true
		out = append(out, observe.CodexDir{Account: account, Dir: dir})
	}
	add("", os.Getenv("CODEX_HOME"))
	if home != "" {
		add("", filepath.Join(home, ".codex"))
		matches, _ := filepath.Glob(filepath.Join(home, ".codex[0-9]*"))
		for _, m := range matches {
			name := filepath.Base(m)[1:]
			if strings.Trim(name[len("codex"):], "0123456789") == "" {
				add(name, m)
			}
		}
	}
	return out
}

// observedMuseDirs is replaced by tests, as observedClaudeDirs.
var observedMuseDirs = museHomes

// museHomes lists the host's muse data folders with sessions in them: syred's own
// XDG_DATA_HOME/muse and ~/.local/share/muse.
func museHomes() []observe.MuseDir {
	home, _ := os.UserHomeDir()
	var out []observe.MuseDir
	seen := map[string]bool{}
	add := func(account, dir string) {
		if dir == "" {
			return
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] || !dirExists(filepath.Join(dir, "sessions")) {
			return
		}
		seen[dir] = true
		out = append(out, observe.MuseDir{Account: account, Dir: dir})
	}
	data := func(xdg string) string {
		if xdg == "" {
			return ""
		}
		return filepath.Join(xdg, "muse")
	}
	add("", data(os.Getenv("XDG_DATA_HOME")))
	if home != "" {
		add("", filepath.Join(home, ".local", "share", "muse"))
	}
	return out
}

// observedGrokDirs is replaced by tests, as observedClaudeDirs.
var observedGrokDirs = grokHomes

// grokHomes lists the host's grok homes with sessions in them: syred's own GROK_HOME
// and ~/.grok.
func grokHomes() []observe.GrokDir {
	home, _ := os.UserHomeDir()
	var out []observe.GrokDir
	seen := map[string]bool{}
	add := func(account, dir string) {
		if dir == "" {
			return
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] || !dirExists(filepath.Join(dir, "sessions")) {
			return
		}
		seen[dir] = true
		out = append(out, observe.GrokDir{Account: account, Dir: dir})
	}
	add("", os.Getenv("GROK_HOME"))
	if home != "" {
		add("", filepath.Join(home, ".grok"))
	}
	return out
}

// observedCopilotDirs is replaced by tests, as observedClaudeDirs.
var observedCopilotDirs = copilotHomes

// copilotHomes lists the host's copilot homes with sessions in them: syred's own
// COPILOT_HOME and ~/.copilot.
func copilotHomes() []observe.CopilotDir {
	home, _ := os.UserHomeDir()
	var out []observe.CopilotDir
	seen := map[string]bool{}
	add := func(account, dir string) {
		if dir == "" {
			return
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] || !dirExists(filepath.Join(dir, "session-state")) {
			return
		}
		seen[dir] = true
		out = append(out, observe.CopilotDir{Account: account, Dir: dir})
	}
	add("", os.Getenv("COPILOT_HOME"))
	if home != "" {
		add("", filepath.Join(home, ".copilot"))
	}
	return out
}

// osProcTable is the process table observed sources check PIDs against.
func osProcTable() observe.CodexProcs { return shells.OSSource() }

// observedAgyDirs is replaced by tests, as observedClaudeDirs.
var observedAgyDirs = agyHomes

// agyHomes lists the host's agy data dir with conversations in it:
// <HOME>/.gemini/antigravity-cli. agy has no config-dir variable of its own.
func agyHomes() []observe.AgyDir {
	home, _ := os.UserHomeDir()
	var out []observe.AgyDir
	seen := map[string]bool{}
	add := func(account, h string) {
		if h == "" {
			return
		}
		dir := filepath.Clean(filepath.Join(h, ".gemini", "antigravity-cli"))
		if seen[dir] || !dirExists(filepath.Join(dir, "conversations")) {
			return
		}
		seen[dir] = true
		out = append(out, observe.AgyDir{Account: account, Dir: dir})
	}
	add("", home)
	return out
}

func isObservedPlaceholderTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "new chat", "new session", "untitled":
		return true
	}
	return false
}
