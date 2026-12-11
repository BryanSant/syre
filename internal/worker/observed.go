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
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	"github.com/BryanSant/syre/internal/worker/shells"
)

const (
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
// reports one external session per row (internal/worker/ownership): a root agent process
// for its whole life, showing the conversation it holds now, keyed by the first one it
// held. Status, tool, model, title and changed files come from that conversation: after
// /clear the row shows the new, empty one (a "New session") and the old one is its
// history at once. A nested agent's conversation is a
// node of its root's tree instead, and a conversation no live process holds is no row.
type observedSessions struct {
	reg     *observe.Registry
	managed *observe.ManagedSet
	emit    func(protocol.ExternalSessionPayload)
	now     func() time.Time
	logger  *slog.Logger
	sources []observe.Source
	// procs is the process table rows are resolved against (nil: holders only).
	procs observe.CodexProcs
	// claudeDirs lists claude's config dirs (sourcedAgents: claude has a source when any
	// exists).
	claudeDirs   func() []observe.ClaudeDir
	codexDirs    func() []observe.CodexDir
	grokDirs     func() []observe.GrokDir
	copilotDirs  func() []observe.CopilotDir
	agyDirs      func() []observe.AgyDir
	museDirs     func() []observe.MuseDir
	piDirs       func() []observe.PiDir
	opencodeDirs func() []observe.OpencodeDir
	kiroDirs     func() []observe.KiroDir

	mu sync.Mutex
	st map[string]*observedState // live conversations, by Session.Key
	rowSet
	known   map[string]observe.Session // by session id, for transcripts
	watches map[string]*transcriptWatch
	// jobs are the background shells and sub-agents each conversation reported, by
	// conversation id; rowJobs is what each row was last sent.
	jobs    map[string]*sessionJobs
	rowJobs map[string]*rowJobs
	// held are row nodes held back for want of their parent.
	held ownership.Holdback
}

type observedState struct {
	// conv is the conversation's id in its agent's store.
	conv      string
	p         protocol.ExternalSessionPayload
	recStatus protocol.ChatStatus // status from the records
	titled    bool                // Title is the agent's title, not a prompt
	named     bool                // Title is the agent's name for the session: a prompt or a title replaces it
	live      bool                // a live process publishes the status
	pid       int                 // its process, when known
	ancestors []int               // parent PID chain, nearest first
	lastWrite time.Time           // the transcript's mtime
	// continuedIn is the conversation it went on in (protocol.EventContinued), "".
	continuedIn string
	// hadWork is set once a prompt, reply, tool call, turn end, title or busy status is
	// seen (or an earlier run reported the session): until then an idle session is ready.
	hadWork bool
	// activityNew: new work was read in it since its row was last reported
	// (a prompt, the agent working again).
	activityNew bool
	// changed are edited files not reported yet.
	changed []string
	// recWaiting is what an awaiting_decision status from the records waits for (its Text).
	recWaiting string
	// lastMessage is the latest top-level assistant message in the current turn,
	// used to populate Settlement when the session reaches idle/done.
	lastMessage string
	// edits are the paths of edit tool calls still running, by tool call id: a result
	// read in a later pass than its call carries no input.
	edits map[string][]string
	// idle is its inferred-idle state (observed_idle.go).
	idle idleNet
}

// observedConfig wires observedSessions into a daemon.
type observedConfig struct {
	ClaudeDirs   func() []observe.ClaudeDir
	CodexDirs    func() []observe.CodexDir
	GrokDirs     func() []observe.GrokDir
	CopilotDirs  func() []observe.CopilotDir
	AgyDirs      func() []observe.AgyDir
	MuseDirs     func() []observe.MuseDir
	PiDirs       func() []observe.PiDir
	OpencodeDirs func() []observe.OpencodeDir
	KiroDirs     func() []observe.KiroDir
	Procs        observe.CodexProcs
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
	o := &observedSessions{managed: &observe.ManagedSet{}, emit: emit, now: cfg.Now, logger: cfg.Logger, st: map[string]*observedState{}}
	if o.now == nil {
		o.now = time.Now
	}
	if o.logger == nil {
		o.logger = slog.Default()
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
	pi := &observe.PiSource{Dirs: cfg.PiDirs, Procs: cfg.Procs, Cwd: procCwd}
	opencode := &observe.OpencodeSource{Dirs: cfg.OpencodeDirs, Procs: cfg.Procs, Cwd: procCwd}
	kiro := &observe.KiroSource{Dirs: cfg.KiroDirs, Procs: cfg.Procs, Cwd: procCwd}
	if cfg.Fresh {
		pi.ProcTTL, pi.ListEvery = -1, -1
		opencode.ProcTTL, kiro.ProcTTL = -1, -1
	}
	o.sources = []observe.Source{claude, codex, grok, copilot, agy, muse, pi, opencode, kiro}
	o.procs = cfg.Procs
	o.claudeDirs, o.codexDirs, o.grokDirs, o.copilotDirs = cfg.ClaudeDirs, cfg.CodexDirs, cfg.GrokDirs, cfg.CopilotDirs
	o.agyDirs, o.museDirs = cfg.AgyDirs, cfg.MuseDirs
	o.piDirs, o.opencodeDirs, o.kiroDirs = cfg.PiDirs, cfg.OpencodeDirs, cfg.KiroDirs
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
	if o.piDirs != nil && len(o.piDirs()) > 0 {
		out["pi"] = true
	}
	if o.opencodeDirs != nil && len(o.opencodeDirs()) > 0 {
		out["opencode"] = true
	}
	if o.kiroDirs != nil && len(o.kiroDirs()) > 0 {
		out["kiro"] = true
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
}

// Poll runs one discovery and read pass, then reports the rows.
func (o *observedSessions) Poll(ctx context.Context) {
	o.reg.Poll(ctx)
	o.resolveRows()
}

// Run runs the registry until ctx ends (observe.Registry.Run: passes when the agents'
// stores change, not on a fixed tick). Each pass holds mu, reports the rows and sends
// new events of transcripts being viewed; passes keep coming every poll interval while
// one is.
func (o *observedSessions) Run(ctx context.Context, mu sync.Locker, send func(protocol.ObservedEvents)) {
	o.reg.Run(ctx, func(pass func()) bool {
		mu.Lock()
		defer mu.Unlock()
		pass()
		o.resolveRows()
		o.pollWatches(ctx, send)
		o.mu.Lock()
		defer o.mu.Unlock()
		return len(o.watches) > 0
	})
}

// handle folds one registry update into its session's state: it creates the state for
// a new live session, applies the session's fields and events, settles the reported
// status, and drops the state once no process holds the session.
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
	var replay hydrated
	if needsHydrate {
		replay = o.hydrate(context.Background(), s)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	st = o.st[key]
	if u.Kind == observe.UpdateRetract {
		// Syre manages it after all: no row shows it (resolveRows ends the row).
		delete(o.st, key)
		return
	}
	if st == nil {
		if !s.Live() {
			// No process holds it: an old file, or one whose process already ended. It is
			// no row (docs/design/activity.md, "The ownership tree").
			return
		}
		account := s.Account
		if account == "" {
			account = s.Agent
		}
		st = &observedState{conv: s.ID, hadWork: u.Carried, p: protocol.ExternalSessionPayload{Agent: s.Agent, Account: account, Source: protocol.ObservedSourceTranscript}}
		o.st[key] = st
	}
	if replay.continuedIn != "" && st.continuedIn == "" {
		st.continuedIn = replay.continuedIn
	}
	if replay.title != "" && (st.p.Title == "" || st.named) {
		st.p.Title, st.titled, st.named = replay.title, replay.titled, false
	}
	st.idle.heard(u, now)
	st.applySession(s)
	for _, ev := range u.Events {
		st.applyEvent(ev, now)
	}
	if s.ContinuedIn != "" {
		st.continuedIn = s.ContinuedIn
	}
	st.live = s.Live()
	st.pid = s.PID
	if len(s.Ancestors) > 0 {
		st.ancestors = append([]int(nil), s.Ancestors...)
	}
	o.applyJobEvents(s, u.Events)
	st.lastWrite = s.ModTime
	st.settleStatus(s)
	if !st.live {
		// Its process let go of it (/clear, /resume elsewhere, an exit): it is its row's
		// history now, or no row's.
		delete(o.st, key)
		return
	}

	st.activityNew = st.activityNew || resumed(u.Events)
}

// applySession copies the session's own fields (cwd and branch, model, client, title)
// onto the reported payload.
func (st *observedState) applySession(s observe.Session) {
	p := &st.p
	if s.Cwd != "" && s.Cwd != p.Cwd {
		p.Cwd = s.Cwd
		p.Branch = gitBranchOf(s.Cwd)
	}
	if s.Model != "" {
		p.Model = s.Model
	}
	if s.Client != "" {
		p.Client = s.Client
	}
	if title := textutil.EllipsizeBytes(textutil.FirstLine(s.Title), 160); title != "" && !protocol.IsPlaceholderChatTitle(title) {
		p.Title, st.titled, st.named, st.hadWork = title, true, false, true
	}
	if name := textutil.EllipsizeBytes(textutil.FirstLine(s.Name), 160); name != "" && (p.Title == "" || st.named) {
		p.Title, st.named = name, true
	}
}

// applyEvent folds one transcript event into the state: model, recorded status, title,
// last message, continuation and the edits of tool calls.
func (st *observedState) applyEvent(ev protocol.AgentChatEvent, now time.Time) {
	p := &st.p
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
		if title := textutil.EllipsizeBytes(textutil.FirstLine(ev.Text), 160); title != "" && !protocol.IsPlaceholderChatTitle(title) {
			p.Title, st.titled, st.named, st.hadWork = title, true, false, true
		}
	case protocol.EventUserMessage:
		st.lastMessage, st.hadWork, st.continuedIn = "", true, ""
		if !st.titled && (st.named || p.Title == "" || protocol.IsPlaceholderChatTitle(p.Title)) {
			p.Title, st.named = textutil.EllipsizeBytes(textutil.FirstLine(ev.Text), 160), false
		}
	case protocol.EventMessage:
		st.hadWork = true
		if ev.ParentToolCallID == "" && strings.TrimSpace(ev.Text) != "" {
			st.lastMessage = ev.Text
		}
	case protocol.EventTurnEnd:
		st.hadWork = true
	case protocol.EventContinued:
		st.continuedIn = ev.ContinuedIn
	case protocol.EventToolCall:
		st.hadWork = true
		st.applyToolCall(ev, now)
	case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventThoughtDelta,
		protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
		protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventError, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched:
	}
}

// applyToolCall tracks a tool call: a running one names the current tool and remembers
// an edit's paths; a finished one clears the tool and, when it was a recent completed
// edit, adds its paths to the changed files.
func (st *observedState) applyToolCall(ev protocol.AgentChatEvent, now time.Time) {
	p := &st.p
	tc := ev.ToolCall
	if tc.Status == protocol.ToolRunning {
		p.Tool = tc.Name
		if tc.Kind == protocol.ToolEdit && len(tc.Paths) > 0 && len(st.edits) < maxPendingEdits {
			if st.edits == nil {
				st.edits = map[string][]string{}
			}
			st.edits[tc.ID] = tc.Paths
		}
		return
	}
	p.Tool = ""
	paths, ok := st.edits[tc.ID]
	delete(st.edits, tc.ID)
	if ok && tc.Status == "completed" && now.Sub(ev.At) < observedRecentEdit {
		st.changed = append(st.changed, paths...)
	}
}

// settleStatus works out the reported status, waiting text, tool and settlement from
// the session's own status, the recorded one and inferred idleness.
func (st *observedState) settleStatus(s observe.Session) {
	p := &st.p
	switch {
	case s.Status != "":
		p.Status = s.Status
	case st.recStatus != "":
		p.Status = st.recStatus
	default:
		p.Status = protocol.ChatStatusIdle
	}
	p.Status = st.idle.status(p.Status) // inferred idle (observed_idle.go)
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
	if p.Status == protocol.ChatStatusIdle && !st.hadWork {
		// Just started, or a new conversation after /clear: the Work Pipeline shows a ready
		// "New session" row, not a finished one.
		p.Status = protocol.ChatStatusReady
	}
	if p.Status == protocol.ChatStatusIdle || p.Status == protocol.ChatStatusDone {
		p.Settlement = protocol.ExtractLastParagraph(st.lastMessage, protocol.MaxSettlementRunes)
	} else {
		p.Settlement = ""
	}
	if p.Status == protocol.ChatStatusIdle {
		p.LastReplyTail = tailRunes(st.lastMessage, protocol.MaxObservedReplyTailRunes)
	} else {
		p.LastReplyTail = ""
	}
}

// tailRunes returns the last maxRunes runes of s (trimmed), advancing past a cut
// partial line when truncated so paragraph boundaries remain intact for prose detection.
func tailRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	cut := string(runes[len(runes)-maxRunes:])
	if nl := strings.IndexByte(cut, '\n'); nl >= 0 && nl < len(cut)-1 {
		cut = strings.TrimSpace(cut[nl+1:])
	}
	return cut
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
	case "pi":
		if o.piDirs == nil {
			return ""
		}
		for _, d := range o.piDirs() {
			if d.Dir == "" {
				continue
			}
			if m, _ := filepath.Glob(filepath.Join(d.Dir, "*", "*_"+sessionID+".jsonl")); len(m) > 0 {
				return m[0]
			}
		}
	case "kiro":
		if o.kiroDirs == nil {
			return ""
		}
		for _, d := range o.kiroDirs() {
			if d.Dir == "" {
				continue
			}
			if m, _ := filepath.Glob(filepath.Join(d.Dir, "sessions", "*", sessionID, "messages.jsonl")); len(m) > 0 {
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

// observedClaudeDirs is replaced by tests so daemons under test never read the
// developer's real claude sessions.
var observedClaudeDirs = claudeConfigDirs

// claudeConfigDirs lists the host's claude config dirs (host observation, independent of
// the subscriptions): syred's own CLAUDE_CONFIG_DIR, if set, ~/.claude, where a claude
// started in a plain terminal keeps its sessions, and any ~/.claude<N> with sessions in it.
func claudeConfigDirs() []observe.ClaudeDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: os.Getenv("CLAUDE_CONFIG_DIR")}, {dir: under(home, ".claude")}}
	// ~/.claude2 and the like: logins kept apart by hand, named after the dir.
	cands = append(cands, numberedHomes(home, "claude", "projects")...)
	return agentHomes(cands, nil, func(account, dir string) observe.ClaudeDir {
		return observe.ClaudeDir{Account: account, Dir: dir}
	})
}

// homeCandidate is a folder an agent may keep its sessions in, and the account it stands
// for ("" the agent's own).
type homeCandidate struct{ account, dir string }

// under is base joined with parts ("" when base is).
func under(base string, parts ...string) string {
	if base == "" {
		return ""
	}
	return filepath.Join(append([]string{base}, parts...)...)
}

// numberedHomes are home's ~/.<name><N> folders (logins kept apart by hand), each
// named after its folder and kept only when it holds sub ("" any).
func numberedHomes(home, name, sub string) []homeCandidate {
	if home == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(home, "."+name+"[0-9]*"))
	var out []homeCandidate
	for _, m := range matches {
		account := filepath.Base(m)[1:]
		if strings.Trim(account[len(name):], "0123456789") == "" && (sub == "" || dirExists(filepath.Join(m, sub))) {
			out = append(out, homeCandidate{account: account, dir: m})
		}
	}
	return out
}

// agentHomes is the candidates that hold an agent's sessions (has; nil keeps every one),
// in order and once each, "~/" expanded and the path cleaned, made into mk's type.
func agentHomes[T any](cands []homeCandidate, has func(dir string) bool, mk func(account, dir string) T) []T {
	home, _ := os.UserHomeDir()
	var out []T
	seen := map[string]bool{}
	for _, c := range cands {
		dir := c.dir
		if dir == "" {
			continue
		}
		if strings.HasPrefix(dir, "~/") && home != "" {
			dir = filepath.Join(home, dir[2:])
		}
		dir = filepath.Clean(dir)
		if seen[dir] || has != nil && !has(dir) {
			continue
		}
		seen[dir] = true
		out = append(out, mk(c.account, dir))
	}
	return out
}

// holds is a has for agentHomes: the folder holds the sub folder.
func holds(sub ...string) func(dir string) bool {
	return func(dir string) bool { return dirExists(filepath.Join(append([]string{dir}, sub...)...)) }
}

// observedCodexDirs is replaced by tests, as observedClaudeDirs.
var observedCodexDirs = codexHomes

// codexHomes lists the host's codex homes with sessions in it: syred's own CODEX_HOME,
// ~/.codex, and any ~/.codex<N>.
func codexHomes() []observe.CodexDir {
	home, _ := os.UserHomeDir()
	cands := append([]homeCandidate{{dir: os.Getenv("CODEX_HOME")}, {dir: under(home, ".codex")}}, numberedHomes(home, "codex", "")...)
	has := func(dir string) bool { return holds("sessions")(dir) || holds("agent-host", "sessions")(dir) }
	return agentHomes(cands, has, func(account, dir string) observe.CodexDir {
		return observe.CodexDir{Account: account, Dir: dir}
	})
}

// observedMuseDirs is replaced by tests, as observedClaudeDirs.
var observedMuseDirs = museHomes

// museHomes lists the host's muse data folders with sessions in them: syred's own
// XDG_DATA_HOME/muse and ~/.local/share/muse.
func museHomes() []observe.MuseDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: under(os.Getenv("XDG_DATA_HOME"), "muse")}, {dir: under(home, ".local", "share", "muse")}}
	return agentHomes(cands, holds("sessions"), func(account, dir string) observe.MuseDir {
		return observe.MuseDir{Account: account, Dir: dir}
	})
}

// observedPiDirs is replaced by tests, as observedClaudeDirs.
var observedPiDirs = piHomes

// piHomes lists the host's pi sessions folders: syred's own PI_CODING_AGENT_SESSION_DIR,
// PI_CODING_AGENT_DIR/sessions and ~/.pi/agent/sessions, each only when it exists.
func piHomes() []observe.PiDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{
		{dir: os.Getenv("PI_CODING_AGENT_SESSION_DIR")},
		{dir: under(os.Getenv("PI_CODING_AGENT_DIR"), "sessions")},
		{dir: under(home, ".pi", "agent", "sessions")},
	}
	return agentHomes(cands, holds(), func(_, dir string) observe.PiDir { return observe.PiDir{Dir: dir} })
}

// observedOpencodeDirs is replaced by tests, as observedClaudeDirs.
var observedOpencodeDirs = opencodeHomes

// opencodeHomes lists the host's opencode data folders holding its database: syred's own
// XDG_DATA_HOME/opencode and ~/.local/share/opencode.
func opencodeHomes() []observe.OpencodeDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: under(os.Getenv("XDG_DATA_HOME"), "opencode")}, {dir: under(home, ".local", "share", "opencode")}}
	has := func(dir string) bool { return regularFileExists(filepath.Join(dir, "opencode.db")) }
	return agentHomes(cands, has, func(_, dir string) observe.OpencodeDir { return observe.OpencodeDir{Dir: dir} })
}

// observedKiroDirs is replaced by tests, as observedClaudeDirs.
var observedKiroDirs = kiroHomes

// kiroHomes lists the host's kiro-cli homes with sessions in them: syred's own KIRO_HOME
// and ~/.kiro.
func kiroHomes() []observe.KiroDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: os.Getenv("KIRO_HOME")}, {dir: under(home, ".kiro")}}
	return agentHomes(cands, holds("sessions"), func(_, dir string) observe.KiroDir { return observe.KiroDir{Dir: dir} })
}

// observedGrokDirs is replaced by tests, as observedClaudeDirs.
var observedGrokDirs = grokHomes

// grokHomes lists the host's grok homes with sessions in them: syred's own GROK_HOME
// and ~/.grok.
func grokHomes() []observe.GrokDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: os.Getenv("GROK_HOME")}, {dir: under(home, ".grok")}}
	return agentHomes(cands, holds("sessions"), func(account, dir string) observe.GrokDir {
		return observe.GrokDir{Account: account, Dir: dir}
	})
}

// observedCopilotDirs is replaced by tests, as observedClaudeDirs.
var observedCopilotDirs = copilotHomes

// copilotHomes lists the host's copilot homes with sessions in them: syred's own
// COPILOT_HOME and ~/.copilot.
func copilotHomes() []observe.CopilotDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: os.Getenv("COPILOT_HOME")}, {dir: under(home, ".copilot")}}
	return agentHomes(cands, holds("session-state"), func(account, dir string) observe.CopilotDir {
		return observe.CopilotDir{Account: account, Dir: dir}
	})
}

// osProcTable is the process table observed sources check PIDs against.
func osProcTable() observe.CodexProcs { return shells.OSSource() }

// observedAgyDirs is replaced by tests, as observedClaudeDirs.
var observedAgyDirs = agyHomes

// agyHomes lists the host's agy data dir with conversations in it:
// <HOME>/.gemini/antigravity-cli. agy has no config-dir variable of its own.
func agyHomes() []observe.AgyDir {
	home, _ := os.UserHomeDir()
	cands := []homeCandidate{{dir: under(home, ".gemini", "antigravity-cli")}}
	return agentHomes(cands, holds("conversations"), func(account, dir string) observe.AgyDir {
		return observe.AgyDir{Account: account, Dir: dir}
	})
}
