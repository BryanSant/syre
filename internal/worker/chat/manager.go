package chat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/ownership"

	"github.com/BryanSant/syre/internal/agentprofile"
	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/pipeline"
)

// Sink receives every stamped event (ChatID, Seq and At set). It must not block: syred
// queues events as control messages.
type Sink func(protocol.AgentChatEvent)

// BinaryFinder finds an agent CLI's executable on this machine. *AccountRegistry
// implements it.
type BinaryFinder interface {
	Binary(agent string) (string, bool)
}

// Defaults for ManagerOptions.
const (
	DefaultIdleTimeout   = 15 * time.Minute
	DefaultCancelGrace   = 15 * time.Second
	DefaultOpenTimeout   = 2 * time.Minute
	DefaultCloseTimeout  = 10 * time.Second
	defaultSweepInterval = 30 * time.Second
)

// ManagerOptions configures a Manager.
type ManagerOptions struct {
	// Engines maps agent name to engine. More can be added with Register.
	Engines map[string]Engine
	// Binaries finds the agent CLIs (nil: lookups fail; the mock engine needs none).
	Binaries BinaryFinder
	Sink     Sink
	Logger   *slog.Logger
	// History, when set, asks the hub for a chat's raw-tail replay for the prompt of
	// turn turnID ("" when the chat has nothing to replay): what an engine puts before
	// the first prompt of an agent session it had to start anew because the chat's own
	// could not be resumed (protocol.AgentChatOpen.EngineHistory).
	History func(ctx context.Context, chatID, turnID string) (string, error)

	// IdleTimeout closes an engine with no turn running after this long (resumed on the
	// next prompt). Default 15 min.
	IdleTimeout time.Duration
	// KeepOpen, when set, keeps an idle engine open while it reports true for the chat
	// (its process tree still runs commands: closing the engine would end them).
	KeepOpen func(chatID string) bool
	// CancelGrace is how long a cancelled turn may take to end before the manager ends it
	// itself with StopReason "canceled". Default 15 s.
	CancelGrace time.Duration
	// SweepInterval is how often idle sessions and cancel grace are checked. Default 30 s.
	SweepInterval time.Duration
	// OnFailure is called (on its own goroutine) for every EventError, e.g. to refresh
	// capabilities after auth or usage_limit failures.
	OnFailure func(chatID, accountID string, err protocol.AgentChatError)
	// OnRateLimit is called (on its own goroutine) with the account's subscription window
	// state seen in a chat: every EventRateLimit, and an exhausted window derived from an
	// ErrKindUsageLimit error. syred feeds it into the cached capabilities.
	OnRateLimit func(accountID string, rl protocol.AgentRateLimit)
	// LaunchGate, when set, is asked before an engine starts its agent and released once
	// the engine is open (or failed to open): it refuses while that agent's CLI is being
	// updated on this machine, and the turn fails with its error.
	LaunchGate func(agent string) (release func(), err error)
	// CheckApproval, when set, vets the requested approval mode before an engine starts
	// (syred --sandbox refuses full-access modes). A non-nil error fails the turn.
	CheckApproval func(agent, accountID string, mode protocol.ApprovalMode) error
	// SeqBase returns the first Seq of a chat in this process. The default is the current
	// time in milliseconds × 1000, so Seq keeps increasing across syred restarts.
	SeqBase func() int64
	// Now is the clock (tests).
	Now func() time.Time
	// OnActivity, when set, receives the chat's derived activity (thinking, working,
	// speaking, ...) whenever it changes. It is called with the chat's lock held and must
	// not block (syred hands it to a rate-limiting activity.Publisher).
	OnActivity func(protocol.SessionActivity, []ownership.Call)
	// OnOpenChatsChange, when set, is called (outside chat locks) whenever a chat engine
	// opens or closes so syred can push an immediate open_chats heartbeat to the hub.
	OnOpenChatsChange func()
	// MachineName is included in post-turn RunDigests for issue-backed chats.
	MachineName string
	// VerifyTimeout overrides the default 20m timeout of an issue gate's steps when
	// AgentChatOpen.VerifyTimeoutSeconds is not set.
	VerifyTimeout time.Duration
	// ProvisionBindings, when set, provisions per-repo issue checkouts before opening
	// an issue-backed chat engine.
	ProvisionBindings func(ctx context.Context, issueSID, requestedRoot string, bindings []protocol.TaskRepoBinding) (ProvisionedCheckouts, error)
	// SkillPluginDir is the folder AgentChatOpen.Skills are installed into (see
	// skills.go; syred: SkillPluginDir(state dir)). Empty: skills are not installed.
	SkillPluginDir string
	// SkillHome is the home folder holding the user skill folders of agents that only
	// read skills from there (agy, muse). Empty: the user's home.
	SkillHome string
	// ResolveWorkspaceRoots, when set, supplies this machine's locally known
	// workspace root candidates (policy overrides, allowed_roots, checkout_roots,
	// locally probed WorkspaceRoots, and workdirRoot) for the Auto-mode sandbox guard.
	ResolveWorkspaceRoots func() WorkspaceRootConfig
	// OnTurnSnapshot, when set, receives each turn's snapshots once the turn ended, for
	// chats whose open carries a snapshot spec (snapshots.go); syred spools them to the
	// hub. Unset: no turn is snapshotted.
	OnTurnSnapshot func(protocol.TurnSnapshot)
	// StateDir is syred's state folder: each chat's agent config folder (its slot, where
	// the agent CLI keeps its conversations) is <StateDir>/sessions/<chat id>. Empty: the
	// Syre home's state folder.
	StateDir string
	// SnapshotLimits and SnapshotBudget bound each repo's snapshot (zero: gitutil's
	// defaults).
	SnapshotLimits gitutil.SnapshotLimits
	SnapshotBudget time.Duration
}

// Manager owns every chat session on this worker: ChatID → engine session, per-chat Seq,
// one turn at a time, idle close with resume, and shutdown. Whether a turn is stuck is the
// hub's call (docs/design/stall-handling.md); the manager reports progress (Progress).
//
// All operations of one chat run in order on that chat's own goroutine, so callers (the
// daemon's read loop) never block on an engine.
type Manager struct {
	opts ManagerOptions
	log  *slog.Logger

	mu      sync.Mutex
	engines map[string]Engine
	chats   map[string]*chatState
	closed  bool

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	unsubShed func()
}

// chatState is one chat. Operations are serialized by the op queue; mu guards the fields
// below and event emission (so Seq order equals sink order).
type chatState struct {
	id string

	// lastStatus is the last EventStatus emitted, to drop repeats (engines and the
	// manager both report starting/working); reset by turn_end and error.
	lastStatus protocol.ChatStatus

	qmu     sync.Mutex
	queue   []func()
	running bool

	mu             sync.Mutex
	opts           protocol.AgentChatOpen
	acct           Account
	credCleanup    func()
	sess           Session
	gen            int // incremented whenever sess is replaced or dropped
	agentSessionID string
	seq            int64
	turnID         string
	turnActive     bool
	cancelAt       time.Time // when a cancel was requested for the running turn
	lastActivity   time.Time
	// Progress signals (Progress): the engine's last event, the last tool call it
	// completed, and the running command tool calls of the main agent.
	streamAt   time.Time
	toolDoneAt time.Time
	commands   map[string]*runningCommand
	pending    map[string]bool // open elicitations
	errorSeen  bool            // an EventError was emitted by the current open attempt
	// held is non-nil while an issue turn's end is processed off the engine's reader
	// (its git capture and gate can take many minutes): the engine's later events wait
	// here, in order, so the reader keeps draining the agent's output meanwhile.
	held []heldEvent
	// suspended: the user froze this chat's engine process tree. No idle close or new
	// turns until Resume.
	suspended bool
	// shed is set when the guardrails shed this chat's engine or verify command; the
	// next turn end or error is reported as memory_pressure_shed.
	shed *guard.Evidence
	// act derives the chat's live activity from the events it emits.
	act *activity.Chat
	// subLogs and jobOutputs retain per-sub-agent live events and background shell
	// output paths for MsgJobDetail on managed chats.
	subLogs    map[string]*subagentLog
	jobOutputs map[string]string

	// Issue-backed chat state (checkout provisioning + per-turn digest signals).
	effectiveDir     string
	checkouts        []protocol.TaskCheckout
	checkoutBaseSHAs map[string]string
	turnAttempt      int
	turnStartedAt    time.Time
	turnWait         time.Duration
	toolStarts       map[string]time.Time
	elicitStarts     map[string]time.Time
	turnMessageBuf   strings.Builder
	turnLastMessage  string
	turnToolOutput   strings.Builder
	verifying        bool
	verifyCancel     context.CancelFunc
	// stderrTail is the engine stderr captured after the session is closed, so
	// inspect can still read it once the process is gone.
	stderrTail string
	// snap is the running turn's snapshots (its before snapshots taken); lastSnap each
	// repo's last snapshot, whose commit an unchanged tree reuses (snapshots.go).
	snap     *turnSnaps
	lastSnap map[string]gitutil.Snapshot
}

// Suspender is implemented by sessions that can freeze and thaw their engine (every
// real engine via its process tree; the mock in process).
type Suspender interface {
	Suspend() error
	Resume() error
}

// NewManager creates a Manager and starts its sweeper.
func NewManager(opts ManagerOptions) *Manager {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	if opts.CancelGrace <= 0 {
		opts.CancelGrace = DefaultCancelGrace
	}
	if opts.VerifyTimeout <= 0 {
		opts.VerifyTimeout = pipeline.DefaultTimeout
	}
	if opts.SweepInterval <= 0 {
		opts.SweepInterval = defaultSweepInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.SeqBase == nil {
		opts.SeqBase = func() int64 { return time.Now().UnixMilli() * 1000 }
	}
	if opts.Sink == nil {
		opts.Sink = func(protocol.AgentChatEvent) {}
	}
	if opts.SnapshotLimits.MaxFileBytes <= 0 {
		opts.SnapshotLimits.MaxFileBytes = gitutil.DefaultSnapshotMaxFileBytes
	}
	if opts.SnapshotLimits.MaxTotalBytes <= 0 {
		opts.SnapshotLimits.MaxTotalBytes = gitutil.DefaultSnapshotMaxTurnBytes
	}
	if opts.SnapshotBudget <= 0 {
		opts.SnapshotBudget = gitutil.DefaultSnapshotBudget
	}
	m := &Manager{
		opts:    opts,
		log:     opts.Logger,
		engines: map[string]Engine{},
		chats:   map[string]*chatState{},
		stop:    make(chan struct{}),
	}
	for agent, e := range opts.Engines {
		if e != nil {
			m.engines[agent] = e
		}
	}
	m.unsubShed = guard.OnShed(m.onShed)
	m.wg.Add(1)
	go m.sweepLoop()
	return m
}

// onShed records a guardrails shed of one of this manager's chats. It runs before the
// process is killed, so the exit that follows is reported as a shed, not a crash.
func (m *Manager) onShed(ev guard.Evidence) {
	id, ok := strings.CutPrefix(ev.Owner, "verify:")
	if !ok {
		id = ev.Owner
	}
	if id == "" {
		return
	}
	c := m.chat(id, false)
	if c == nil {
		return
	}
	c.mu.Lock()
	c.shed = &ev
	c.mu.Unlock()
}

// shedChatEvent replaces a turn end or engine error with the shed outcome.
func shedChatEvent(ev protocol.AgentChatEvent, shed guard.Evidence) protocol.AgentChatEvent {
	return protocol.AgentChatEvent{
		Kind:   protocol.EventError,
		TurnID: ev.TurnID,
		Error: &protocol.AgentChatError{
			Kind:      protocol.ErrKindMemoryPressureShed,
			Message:   ShedMessage(shed),
			Shed:      ShedEvidence(shed),
			Retryable: true,
		},
	}
}

// Register adds (or replaces) the engine for its Agent().
func (m *Manager) Register(e Engine) {
	m.RegisterFor(e.Agent(), e)
}

// RegisterFor adds (or replaces) the engine serving agent (one engine value may serve
// several agents, e.g. the ACP engine).
func (m *Manager) RegisterFor(agent string, e Engine) {
	m.mu.Lock()
	m.engines[agent] = e
	m.mu.Unlock()
}

// Engine returns the engine registered for agent.
func (m *Manager) Engine(agent string) (Engine, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.engines[agent]
	return e, ok
}

// Agents lists agents with a registered engine.
func (m *Manager) Agents() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.engines))
	for a := range m.engines {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// chat returns the chat state, creating it when create is set.
func (m *Manager) chat(id string, create bool) *chatState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	c := m.chats[id]
	if c == nil && create {
		c = &chatState{id: id, seq: m.opts.SeqBase(), pending: map[string]bool{}, lastActivity: m.opts.Now(), act: activity.NewChat(id)}
		m.chats[id] = c
	}
	return c
}

// enqueue runs op on the chat's goroutine after earlier ops.
func (m *Manager) enqueue(c *chatState, op func()) {
	c.qmu.Lock()
	c.queue = append(c.queue, op)
	if c.running {
		c.qmu.Unlock()
		return
	}
	c.running = true
	c.qmu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			c.qmu.Lock()
			if len(c.queue) == 0 {
				c.running = false
				c.qmu.Unlock()
				return
			}
			next := c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
			c.qmu.Unlock()
			next()
		}
	}()
}

// --- public operations (non-blocking) -------------------------------------------------

// Open opens or re-attaches to the chat's engine session. Idempotent per ChatID.
func (m *Manager) Open(o protocol.AgentChatOpen) {
	if o.ChatID == "" {
		return
	}
	restrictOrchestrator(&o)
	c := m.chat(o.ChatID, true)
	if c == nil {
		return
	}
	m.enqueue(c, func() { m.doOpen(c, o) })
}

// Prompt starts a turn (reopening the engine with resume if it was closed).
func (m *Manager) Prompt(p protocol.AgentChatPrompt) {
	if p.ChatID == "" {
		return
	}
	c := m.chat(p.ChatID, true)
	if c == nil {
		return
	}
	if p.Steer {
		m.enqueue(c, func() { m.doSteer(c, p) })
		return
	}
	m.enqueue(c, func() { m.doPrompt(c, p) })
}

// Respond answers an elicitation.
func (m *Manager) Respond(r protocol.AgentChatRespond) {
	c := m.chat(r.ChatID, false)
	if c == nil {
		m.emitDetached(r.ChatID, "", errEvent(protocol.ErrKindProtocol, "chat is not open on this worker", false))
		return
	}
	m.enqueue(c, func() { m.doRespond(c, r) })
}

// Control changes model/effort/approval mode or cancels the running turn.
// restrictOrchestrator fixes the approval of an Orchestrator chat (FleetTools). The
// Orchestrator acts through Syre's tools and runs nothing on its own machine, so its
// agent always runs in Ask, whatever mode the chat was given: in Ask every local action
// that changes or runs something asks first, and each engine answers that request itself
// (Syre's own tools allowed, the rest refused) without showing it to anyone. An engine
// with a way to remove local tools outright does that as well.
// orchestratorLocalToolRefusal is what the Orchestrator's agent is told when it reaches
// for a local tool.
const orchestratorLocalToolRefusal = "The Orchestrator runs and changes nothing on its own machine. Use the syre tools: fleet_exec runs a command on a machine, manage_work dispatches work."

func restrictOrchestrator(o *protocol.AgentChatOpen) {
	if !o.FleetTools {
		return
	}
	o.ApprovalMode = protocol.ApprovalModeAsk
	o.AutoApproveWorkdir = false
}

func (m *Manager) Control(ctl protocol.AgentChatControl) {
	c := m.chat(ctl.ChatID, false)
	if c == nil {
		return
	}
	m.enqueue(c, func() { m.doControl(c, ctl) })
}

// Suspend freezes the chat's engine process tree (SIGSTOP of its process group on Unix,
// thread suspension on Windows) and reports ChatStatusSuspended. It runs immediately,
// not behind the chat's queued operations, so a long open or prompt can't delay it.
func (m *Manager) Suspend(chatID string) {
	c := m.chat(chatID, true)
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.suspended {
		c.mu.Unlock()
		return
	}
	sess := c.sess
	c.mu.Unlock()
	if sp, ok := sess.(Suspender); ok && sess != nil {
		if err := sp.Suspend(); err != nil {
			m.emitDetachedTurn(c, "", errEvent(protocol.ErrKindOther, "could not suspend the agent: "+err.Error(), true))
			return
		}
	}
	c.mu.Lock()
	c.suspended = true
	m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusSuspended})
	c.mu.Unlock()
}

// Resume thaws a suspended chat. A turn that was running continues (status working, or
// awaiting_decision while an elicitation waits).
func (m *Manager) Resume(chatID string) {
	c := m.chat(chatID, false)
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.suspended {
		c.mu.Unlock()
		return
	}
	sess := c.sess
	c.mu.Unlock()
	if sp, ok := sess.(Suspender); ok && sess != nil {
		if err := sp.Resume(); err != nil {
			m.emitDetachedTurn(c, "", errEvent(protocol.ErrKindOther, "could not resume the agent: "+err.Error(), true))
			return
		}
	}
	c.mu.Lock()
	c.suspended = false
	now := m.opts.Now()
	c.lastActivity = now
	switch {
	case c.turnActive && len(c.pending) > 0:
		m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: c.turnID, Status: protocol.ChatStatusAwaitingDecision})
	case c.turnActive:
		m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: c.turnID, Status: protocol.ChatStatusWorking})
	default:
		c.lastStatus = "" // the hub restores the chat's previous status
	}
	c.mu.Unlock()
}

// thawForClose resumes a suspended session before it is closed: a frozen process can't
// act on the termination request.
func (m *Manager) thawForClose(c *chatState, s Session) {
	c.mu.Lock()
	was := c.suspended
	c.suspended = false
	c.mu.Unlock()
	if sp, ok := s.(Suspender); ok && was && s != nil {
		_ = sp.Resume()
	}
}

// CloseChat ends the chat's engine process; the chat can be resumed by a later Open or
// Prompt. Seq continues.
func (m *Manager) CloseChat(chatID string) {
	c := m.chat(chatID, false)
	if c == nil {
		return
	}
	m.enqueue(c, func() { m.closeSession(c, "closed by hub") })
}

// CloseChatWait ends the chat's engine process and waits until the session has closed
// (releasing any exclusive session locks) or ctx expires. When cancelTurn is true and a
// turn is running, it cancels the turn and waits up to grace before closing.
func (m *Manager) CloseChatWait(ctx context.Context, chatID string, cancelTurn bool, grace time.Duration) error {
	done := m.closeChatGracefully(ctx, chatID, cancelTurn, grace, "released by hub")
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StopChat performs a graceful stop of an agent chat: thaws if suspended, cancels any
// in-flight turn, waits up to grace (default 10s, max 300s) for the turn to end, and
// then closes the session (killing the engine process group / job object if still alive).
func (m *Manager) StopChat(chatID string, grace time.Duration) {
	m.closeChatGracefully(context.Background(), chatID, true, grace, "stopped by hub")
}

// closeChatGracefully closes the chat's session on its op queue: at once, or, when
// cancelTurn is set and a turn runs, after cancelling it and waiting up to grace (default
// 10s, max 300s) or until ctx ends for the turn to end. The channel is closed once the
// session is closed or there was none.
func (m *Manager) closeChatGracefully(ctx context.Context, chatID string, cancelTurn bool, grace time.Duration, why string) <-chan struct{} {
	if grace <= 0 {
		grace = time.Duration(protocol.DefaultStopGraceS) * time.Second
	}
	grace = min(grace, time.Duration(protocol.MaxStopGraceS)*time.Second)
	done := make(chan struct{})
	c := m.chat(chatID, false)
	if c == nil {
		close(done)
		return done
	}
	m.enqueue(c, func() {
		c.mu.Lock()
		sess := c.sess
		turnActive := c.turnActive
		gen := c.gen
		c.mu.Unlock()
		if sess == nil {
			close(done)
			return
		}
		m.thawForClose(c, sess)
		if !cancelTurn || !turnActive {
			m.closeSession(c, why)
			close(done)
			return
		}
		m.doControl(c, protocol.AgentChatControl{ChatID: chatID, Cancel: true})
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.awaitTurnEnd(ctx, c, gen, grace)
			m.enqueue(c, func() {
				defer close(done)
				c.mu.Lock()
				same := c.gen == gen && c.sess != nil
				c.mu.Unlock()
				if same {
					m.closeSession(c, why)
				}
			})
		}()
	})
	return done
}

// awaitTurnEnd waits until the turn of session gen has ended (or the session is gone),
// for at most grace, until ctx ends or the manager stops.
func (m *Manager) awaitTurnEnd(ctx context.Context, c *chatState, gen int, grace time.Duration) {
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		c.mu.Lock()
		finished := c.gen != gen || !c.turnActive || c.sess == nil
		c.mu.Unlock()
		if finished {
			return
		}
		select {
		case <-deadline.C:
			return
		case <-ctx.Done():
			return
		case <-m.stop:
			return
		case <-tick.C:
		}
	}
}

// Discarder is implemented by engines that can delete what they stored for a session
// (a side-conversation fork that is no longer needed).
type Discarder interface {
	Discard(acct Account, opts protocol.AgentChatOpen, agentSessionID string) error
}

// DiscardChat ends the chat's engine, deletes what the engine stored for its session
// (engines implementing Discarder; only forks), and forgets the chat.
func (m *Manager) DiscardChat(chatID string) {
	m.dropChat(chatID, true)
}

// ForgetChat ends the chat's engine and forgets the chat (it was deleted on the hub);
// what the engine stored for its session stays.
func (m *Manager) ForgetChat(chatID string) {
	m.dropChat(chatID, false)
}

// dropChat ends the chat's engine, deletes what the engine stored for its session when
// discard is set, and removes the chat's state.
func (m *Manager) dropChat(chatID string, discard bool) {
	c := m.chat(chatID, false)
	if c == nil {
		return
	}
	why := "deleted on the hub"
	if discard {
		why = "discarded by hub"
	}
	m.enqueue(c, func() {
		m.closeSession(c, why)
		if discard {
			m.discardSession(c)
		}
		m.mu.Lock()
		if m.chats[chatID] == c {
			delete(m.chats, chatID)
		}
		m.mu.Unlock()
	})
}

// discardSession deletes what the chat's engine stored for its session (engines
// implementing Discarder).
func (m *Manager) discardSession(c *chatState) {
	c.mu.Lock()
	o, sid, acct := c.opts, c.agentSessionID, c.acct
	c.mu.Unlock()
	// A chat never opened by this syred has no account (its lease comes with an open),
	// so there is no session of it to discard here.
	if acct.ID == "" {
		return
	}
	eng, ok := m.Engine(o.Agent)
	if !ok {
		return
	}
	d, ok := eng.(Discarder)
	if !ok {
		return
	}
	if cwd, err := ResolveCwd(o.Cwd); err == nil {
		o.Cwd = cwd
	}
	if err := d.Discard(acct, o, sid); err != nil {
		m.log.Warn("discarding a chat session failed", "chat_id", c.id, "err", err)
	}
}

// Shutdown closes every session and stops the manager. It waits for engines to exit (each
// bounded by its own Close) or until ctx ends.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	if m.unsubShed != nil {
		m.unsubShed()
	}
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	m.stopOnce.Do(func() { close(m.stop) })

	var wg sync.WaitGroup
	for _, c := range chats {
		c.mu.Lock()
		s := c.sess
		vcancel := c.verifyCancel
		credCleanup := c.takeCredCleanupLocked()
		c.sess = nil
		c.gen++
		c.turnActive = false
		c.mu.Unlock()
		if vcancel != nil {
			vcancel()
		}
		if s == nil {
			credCleanup()
			continue
		}
		m.thawForClose(c, s)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Close()
			credCleanup()
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		m.log.Warn("agent chat shutdown timed out; some engines may still be exiting")
	}
}

// ChatInfo is a snapshot of one chat for diagnostics and tests.
type ChatInfo struct {
	ChatID         string
	Agent          string
	AccountID      string
	Open           bool
	TurnActive     bool
	TurnID         string
	AgentSessionID string
	LastSeq        int64
	Cancelling     bool // a cancel was requested for the running turn
	FleetTools     bool // an Orchestrator chat (not counted as an active session)
}

// ProcessIDer is implemented by sessions backed by an agent process (every real engine),
// so syred can count the shells under it.
type ProcessIDer interface {
	ProcessID() int
}

// ProcessIDs returns the agent process id of every chat whose engine runs (chat id →
// pid).
func (m *Manager) ProcessIDs() map[string]int {
	m.mu.Lock()
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	out := map[string]int{}
	for _, c := range chats {
		c.mu.Lock()
		sess := c.sess
		c.mu.Unlock()
		if p, ok := sess.(ProcessIDer); ok && sess != nil {
			if pid := p.ProcessID(); pid > 0 {
				out[c.id] = pid
			}
		}
	}
	return out
}

// Chats returns snapshots of all known chats.
func (m *Manager) Chats() []ChatInfo {
	m.mu.Lock()
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	out := make([]ChatInfo, 0, len(chats))
	for _, c := range chats {
		c.mu.Lock()
		out = append(out, ChatInfo{
			ChatID: c.id, Agent: c.opts.Agent, AccountID: c.acct.ID, Open: c.sess != nil,
			TurnActive: c.turnActive, TurnID: c.turnID, AgentSessionID: c.agentSessionID, LastSeq: c.seq,
			Cancelling: c.turnActive && !c.cancelAt.IsZero(),
			FleetTools: c.opts.FleetTools,
		})
		c.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChatID < out[j].ChatID })
	return out
}

// --- operations (run on the chat goroutine) -------------------------------------------

func (m *Manager) doOpen(c *chatState, o protocol.AgentChatOpen) {
	c.mu.Lock()
	if c.effectiveDir != "" && o.IssueSID != "" && o.IssueSID == c.opts.IssueSID && (o.Cwd == "" || o.Cwd == c.effectiveDir) {
		o.Cwd = c.effectiveDir
	}
	alive := c.sess != nil
	sameTarget := c.opts.Agent == o.Agent && c.opts.AccountID == o.AccountID && c.opts.Cwd == o.Cwd && c.opts.UseGitBash == o.UseGitBash
	c.mu.Unlock()
	if alive && sameTarget {
		// Re-attach: apply changed settings live and report the session as ready.
		ctl := protocol.AgentChatControl{ChatID: c.id}
		c.mu.Lock()
		if o.Model != "" && o.Model != c.opts.Model {
			ctl.Model = o.Model
		}
		if o.Effort != "" && o.Effort != c.opts.Effort {
			ctl.Effort = o.Effort
		}
		if o.ApprovalMode != "" && o.ApprovalMode != c.opts.ApprovalMode {
			ctl.ApprovalMode = o.ApprovalMode
		}
		o.AgentSessionID = c.agentSessionID
		c.opts = o
		c.lastActivity = m.opts.Now()
		c.mu.Unlock()
		if ctl.Model != "" || ctl.Effort != "" || ctl.ApprovalMode != "" {
			m.doControl(c, ctl)
		}
		c.mu.Lock()
		m.emitLocked(c, protocol.AgentChatEvent{
			Kind: protocol.EventSessionReady, AgentSessionID: c.agentSessionID,
			Model: c.opts.Model, Effort: c.opts.Effort, ApprovalMode: c.opts.ApprovalMode,
			Workdir: c.effectiveDir, Checkouts: c.checkouts,
		})
		c.mu.Unlock()
		return
	}
	if alive {
		// Different agent/account/cwd: replace the engine.
		m.closeSession(c, "reopened with different settings")
	}
	c.mu.Lock()
	prev := c.agentSessionID
	sameAgent := c.opts.Agent == o.Agent && c.opts.AccountID == o.AccountID && c.opts.Cwd == o.Cwd
	if o.AgentSessionID == "" && sameAgent {
		o.AgentSessionID = prev
	}
	if !sameAgent && o.AgentSessionID == "" {
		// A conversation belongs to one agent account (claude keeps them per config
		// dir): never resume another account's session after switching.
		c.agentSessionID = ""
	}
	c.opts = o
	if o.AgentSessionID != "" {
		c.agentSessionID = o.AgentSessionID
	}
	c.mu.Unlock()
	// The engine is started lazily by the next Prompt: the hub sends open right before
	// prompt, and starting here too made one failure surface twice (and launch twice).
}

// installSkills installs the chat's skills (AgentChatOpen.Skills) and returns the plugin
// folder for the engine, or "" when there are none or they could not be written (the
// chat still opens: its prompt keeps the rules that matter without the skill).
func (m *Manager) installSkills(chatID string, o protocol.AgentChatOpen) string {
	if len(o.Skills) == 0 || m.opts.SkillPluginDir == "" {
		return ""
	}
	home := m.opts.SkillHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	changed, err := InstallSkills(m.opts.SkillPluginDir, home, o.Agent, o.Skills)
	if err != nil {
		m.log.Warn("agent chat: installing skills failed", "chat", chatID, "agent", o.Agent, "err", err)
		return ""
	}
	if changed {
		m.log.Info("agent chat: skills installed", "chat", chatID, "agent", o.Agent, "dir", m.opts.SkillPluginDir)
	}
	return m.opts.SkillPluginDir
}

// ensureOpen starts the engine session if none is running. It reports success; on
// failure an EventError has been emitted (with turnID, if any).
func (m *Manager) ensureOpen(c *chatState, turnID string) bool {
	if m.isClosed() {
		return false
	}
	o, running := c.openOptions()
	if running {
		return true
	}
	if o.Agent == "" {
		m.emitError(c, turnID, errEvent(protocol.ErrKindProtocol, "chat is not open on this worker (agent.chat.open was never received)", false))
		return false
	}
	if !m.provisionCheckouts(c, turnID, &o) {
		return false
	}
	eng, ok := m.preflight(c, turnID, &o)
	if !ok {
		return false
	}
	if m.opts.LaunchGate != nil {
		release, err := m.opts.LaunchGate(o.Agent)
		if err != nil {
			m.emitError(c, turnID, errEvent(protocol.ErrKindOther, err.Error(), true))
			return false
		}
		// Held until c.sess is set (or the open failed), so an update that starts
		// meanwhile sees the open chat.
		defer release()
	}
	acct, credCleanup, ok := m.leaseAccount(c, turnID, o)
	if !ok {
		return false
	}
	gen := m.beginAttempt(c, acct, credCleanup)
	m.engineOptions(c, &o)
	return m.openSession(c, turnID, eng, acct, o, gen)
}

// openOptions returns the options the next engine session opens with (the chat's open
// options, resuming its agent session if it has one), and whether a session is already
// running.
func (c *chatState) openOptions() (protocol.AgentChatOpen, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil {
		return protocol.AgentChatOpen{}, true
	}
	o := c.opts
	if c.agentSessionID != "" {
		o.AgentSessionID = c.agentSessionID
	}
	return o, false
}

// provisionCheckouts points o.Cwd at the chat's checkouts for its bindings, provisioning
// them on the first open and reusing them after. It reports success; on failure an
// EventError has been emitted.
func (m *Manager) provisionCheckouts(c *chatState, turnID string, o *protocol.AgentChatOpen) bool {
	if len(o.Bindings) == 0 || m.opts.ProvisionBindings == nil {
		return true
	}
	c.mu.Lock()
	existingDir := c.effectiveDir
	hasWTs := len(c.checkouts) > 0
	c.mu.Unlock()
	if existingDir != "" && hasWTs {
		o.Cwd = existingDir
		return true
	}
	pctx, pcancel := context.WithTimeout(context.Background(), DefaultOpenTimeout)
	prov, pErr := m.opts.ProvisionBindings(pctx, cmp.Or(strings.TrimSpace(o.IssueSID), c.id), o.Cwd, o.Bindings)
	pcancel()
	if pErr != nil {
		m.emitError(c, turnID, m.provisionErrorEvent(c, pErr))
		return false
	}
	c.mu.Lock()
	c.effectiveDir = prov.Workdir
	c.checkouts = prov.Checkouts
	c.checkoutBaseSHAs = prov.BaseSHAs
	c.opts.Cwd = prov.Workdir
	c.mu.Unlock()
	o.Cwd = prov.Workdir
	return true
}

// provisionErrorEvent is the error event for a failed checkout provisioning: a stack
// conflict asks the user to decide (with a digest for an issue chat), a failed checkout
// prep says why in its digest, anything else is a plain error.
func (m *Manager) provisionErrorEvent(c *chatState, pErr error) protocol.AgentChatEvent {
	var conflictErr *gitutil.StackConflictError
	if errors.As(pErr, &conflictErr) {
		ev := errEvent(protocol.ErrKindConflict, conflictErr.Error(), false)
		c.mu.Lock()
		issueSID := strings.TrimSpace(c.opts.IssueSID)
		if issueSID != "" {
			ev.Digest = &protocol.RunDigest{
				IssueSID: issueSID,
				Attempt:  c.turnAttempt,
				Status:   protocol.DigestStatusAwaitingDecision,
				Machine:  m.opts.MachineName,
				Agent:    c.opts.Agent,
				Model:    c.opts.Model,
				Question: &protocol.DigestQuestion{
					Text:    conflictErr.QuestionText(),
					Context: append([]string(nil), conflictErr.Files...),
				},
			}
		}
		c.mu.Unlock()
		return ev
	}
	// A checkout prep that failed (.syre/checkout.toml: worker/checkout) says why in
	// its digest; the agent never started.
	var prepErr interface {
		Digest(protocol.RunDigest) protocol.RunDigest
	}
	if errors.As(pErr, &prepErr) {
		ev := errEvent(protocol.ErrKindPrepare, pErr.Error(), false)
		c.mu.Lock()
		d := prepErr.Digest(protocol.RunDigest{IssueSID: strings.TrimSpace(c.opts.IssueSID), Attempt: c.turnAttempt,
			Machine: m.opts.MachineName, Agent: c.opts.Agent, Model: c.opts.Model})
		ev.Digest = &d
		c.mu.Unlock()
		return ev
	}
	return errEvent(protocol.ErrKindOther, pErr.Error(), false)
}

// preflight resolves o.Cwd, checks the approval mode is allowed and looks up the agent's
// engine. It reports success; on failure an EventError has been emitted.
func (m *Manager) preflight(c *chatState, turnID string, o *protocol.AgentChatOpen) (Engine, bool) {
	// Resolve the working directory here, for every engine: the hub sends "~" by
	// default, and a missing directory must not be reported as "agent not installed".
	cwd, err := ResolveCwd(o.Cwd)
	if err != nil {
		m.emitError(c, turnID, errEvent(protocol.ErrKindOther, err.Error(), false))
		return nil, false
	}
	o.Cwd = cwd
	if m.opts.CheckApproval != nil && o.ApprovalMode != "" {
		if err := m.opts.CheckApproval(o.Agent, o.AccountID, o.ApprovalMode); err != nil {
			m.emitError(c, turnID, errEvent(protocol.ErrKindOther, err.Error(), false))
			return nil, false
		}
	}
	eng, ok := m.Engine(o.Agent)
	if !ok {
		m.emitError(c, turnID, errEvent(protocol.ErrKindNotFound, fmt.Sprintf("no chat engine for agent %q on this worker", o.Agent), false))
		return nil, false
	}
	return eng, true
}

// leaseAccount builds the account the engine runs as from the chat's subscription
// lease: the agent's binary and the slot environment written for the lease, with the
// cleanup that removes the slot. It reports success; on failure an EventError has been
// emitted.
func (m *Manager) leaseAccount(c *chatState, turnID string, o protocol.AgentChatOpen) (Account, func(), bool) {
	var acct Account
	// Every chat runs on a subscription: the hub sends its lease with the open.
	if o.CredentialLease == nil {
		m.emitError(c, turnID, errEvent(protocol.ErrKindAuth, "the hub sent no subscription lease for this chat", false))
		return acct, nil, false
	}
	acct.Agent = o.Agent
	if o.Agent != MockAgent {
		bin, found := "", false
		if m.opts.Binaries != nil {
			bin, found = m.opts.Binaries.Binary(o.Agent)
		}
		if !found {
			m.emitError(c, turnID, errEvent(protocol.ErrKindNotFound, fmt.Sprintf("%s is not installed on this machine", o.Agent), false))
			return acct, nil, false
		}
		acct.Binary = bin
	}
	acct.ID = cmp.Or(o.CredentialLease.SubscriptionID, o.AccountID)
	acct.Label = cmp.Or(o.CredentialLease.SubscriptionName, acct.ID)
	stateRoot := m.stateRoot()
	buildReq := providers.SlotBuildRequest{
		Provider:      cmp.Or(strings.TrimSpace(o.CredentialLease.Provider), o.Agent),
		SlotDir:       SlotDir(stateRoot, c.id),
		CheckoutPath:  o.Cwd,
		PersistentDir: true,
		SetupMode:     protocol.SetupManaged,
		Bundle:        &protocol.CredentialBundle{Files: o.CredentialLease.Files, EnvVars: o.CredentialLease.EnvVars},
		ProfileCache:  agentprofile.NewCache(filepath.Join(stateRoot, "agent-profiles")),
	}
	if o.AgentSetup != nil {
		if o.AgentSetup.Mode != "" {
			buildReq.SetupMode = o.AgentSetup.Mode
		}
		buildReq.Profile = o.AgentSetup.Profile
		buildReq.ContentHash = o.AgentSetup.ContentHash
		buildReq.IssueTags = o.AgentSetup.IssueTags
		buildReq.MCPSecrets = o.AgentSetup.MCPSecrets
	}
	// A slot an earlier engine left (it died, or its open failed) goes before this one
	// is written into the same directory.
	c.mu.Lock()
	stale := c.takeCredCleanupLocked()
	c.mu.Unlock()
	stale()
	leaseEnv, _, cleanup, pErr := providers.BuildSlot(buildReq)
	if pErr != nil {
		m.emitError(c, turnID, errEvent(protocol.ErrKindAuth, fmt.Sprintf("prepare slot environment: %v", pErr), false))
		return acct, nil, false
	}
	acct.Env = map[string]string{}
	for _, kv := range leaseEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			acct.Env[k] = v
		}
	}
	return acct, cleanup, true
}

// beginAttempt starts a new open attempt: a new generation running as acct, its slot
// cleanup recorded, and the chat shown as starting. It returns the generation.
func (m *Manager) beginAttempt(c *chatState, acct Account, credCleanup func()) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.acct = acct
	c.credCleanup = credCleanup
	c.errorSeen = false
	m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusStarting})
	return c.gen
}

// engineOptions fills what only the engine reads into o: the chat's checkouts, the
// session's workspace roots, the installed skills' plugin folder and the chat's history
// fetch.
func (m *Manager) engineOptions(c *chatState, o *protocol.AgentChatOpen) {
	c.mu.Lock()
	if len(c.checkouts) > 0 {
		o.EngineCheckouts = append([]protocol.TaskCheckout(nil), c.checkouts...)
	}
	c.mu.Unlock()
	if m.opts.ResolveWorkspaceRoots != nil {
		o.EngineWorkspaceRoots = ResolveSessionWorkspaceRoots(o.Cwd, o.EngineCheckouts, m.opts.ResolveWorkspaceRoots())
	}
	o.SkillPluginDir = m.installSkills(c.id, *o)
	if history, id := m.opts.History, c.id; history != nil {
		o.EngineHistory = func(ctx context.Context, turnID string) (string, error) { return history(ctx, id, turnID) }
	}
}

// openSession opens the engine session of attempt gen and installs it as the chat's
// session, watching for its exit. It reports success; when the open failed an
// EventError has been emitted unless the engine already reported one.
func (m *Manager) openSession(c *chatState, turnID string, eng Engine, acct Account, o protocol.AgentChatOpen, gen int) bool {
	emit := func(ev protocol.AgentChatEvent) { m.onEngineEvent(c, gen, ev) }
	ctx, cancel := context.WithTimeout(context.Background(), DefaultOpenTimeout)
	defer cancel()
	sess, err := eng.Open(ctx, withChildMCPEnv(withManagedMarker(acct, c.id), o.MCPServers), o, emit)
	if err != nil || sess == nil {
		if err == nil {
			err = errors.New("engine returned no session")
		}
		c.mu.Lock()
		// errorSeen is reset at the start of this attempt; an engine exit error bumps
		// c.gen, so don't also require gen to match (that produced duplicate errors).
		seen := c.errorSeen
		c.gen++ // drop any late events of the failed attempt
		failedCreds := c.takeCredCleanupLocked()
		c.mu.Unlock()
		failedCreds()
		if !seen {
			m.emitError(c, turnID, errEvent(protocol.ErrKindOther, fmt.Sprintf("could not start %s: %v", o.Agent, err), false))
		}
		return false
	}
	// Session methods are never called with c.mu held: an engine may emit (which takes
	// c.mu) while holding its own lock.
	sid := sess.AgentSessionID()
	c.mu.Lock()
	if c.gen != gen || m.isClosed() {
		// The session died (exit error), was closed while opening, or syred is stopping.
		c.mu.Unlock()
		_ = sess.Close()
		return false
	}
	c.sess = sess
	if sid != "" {
		c.agentSessionID = sid
	}
	c.lastActivity = m.opts.Now()
	c.mu.Unlock()
	m.notifyOpenChatsChange()
	if d, ok := sess.(interface{ Done() <-chan struct{} }); ok {
		m.wg.Add(1)
		go m.watchDone(c, gen, d.Done())
	}
	return true
}

// watchDone turns an engine process exit that the engine did not report into an exit error.
func (m *Manager) watchDone(c *chatState, gen int, done <-chan struct{}) {
	defer m.wg.Done()
	select {
	case <-m.stop:
		return
	case <-done:
	}
	c.mu.Lock()
	if c.gen != gen || c.sess == nil {
		c.mu.Unlock()
		return
	}
	agent := c.opts.Agent
	c.mu.Unlock()
	m.onEngineEvent(c, gen, protocol.AgentChatEvent{
		Kind:  protocol.EventError,
		Error: &protocol.AgentChatError{Kind: protocol.ErrKindExit, Message: agent + " exited unexpectedly"},
	})
}

func (m *Manager) doPrompt(c *chatState, p protocol.AgentChatPrompt) {
	c.mu.Lock()
	if c.suspended {
		c.mu.Unlock()
		m.emitDetachedTurn(c, p.TurnID, errEvent(protocol.ErrKindOther, "this chat is suspended; resume it to continue", true))
		return
	}
	if c.turnActive {
		busy := c.turnID
		c.mu.Unlock()
		ev := errEvent(protocol.ErrKindOther, "a turn is already running in this chat ("+busy+"); wait for it to finish or cancel it", true)
		m.emitDetachedTurn(c, p.TurnID, ev)
		return
	}
	c.lastActivity = m.opts.Now()
	c.mu.Unlock()

	if !m.ensureOpen(c, p.TurnID) {
		return
	}
	m.beginTurnSnapshots(c, p)

	c.mu.Lock()
	sess := c.sess
	if sess == nil {
		c.mu.Unlock()
		m.emitError(c, p.TurnID, errEvent(protocol.ErrKindExit, "the agent session ended before the turn could start", true))
		return
	}
	now := m.opts.Now()
	c.turnActive = true
	c.turnID = p.TurnID
	c.turnAttempt++
	c.turnStartedAt = now
	c.turnWait = 0
	c.toolStarts = nil
	c.elicitStarts = nil
	c.turnMessageBuf.Reset()
	c.turnLastMessage = ""
	c.turnToolOutput.Reset()
	c.cancelAt = time.Time{}
	c.pending = map[string]bool{}
	c.commands = nil
	m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: p.TurnID, Status: protocol.ChatStatusWorking})
	c.mu.Unlock()

	if err := sess.Prompt(context.Background(), p); err != nil {
		c.mu.Lock()
		stillOurs := c.turnActive && c.turnID == p.TurnID
		c.mu.Unlock()
		if stillOurs {
			m.emitError(c, p.TurnID, errEvent(protocol.ErrKindOther, "the agent refused the message: "+err.Error(), true))
		}
	}
}

func (m *Manager) doRespond(c *chatState, r protocol.AgentChatRespond) {
	c.mu.Lock()
	sess := c.sess
	if sess != nil {
		c.lastActivity = m.opts.Now()
	}
	c.mu.Unlock()
	if sess == nil {
		m.emitDetachedTurn(c, "", errEvent(protocol.ErrKindProtocol, "the agent session is not running; the question can no longer be answered", false))
		return
	}
	if err := sess.Respond(context.Background(), r); err != nil {
		c.mu.Lock()
		stillPending := c.pending[r.ElicitationID]
		turn := ""
		if c.turnActive {
			turn = c.turnID
		}
		if stillPending {
			// The answer was refused (e.g. an option the request didn't offer) but the agent
			// is still waiting: stay in awaiting_decision rather than reporting the chat as failed.
			m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: turn,
				Status: protocol.ChatStatusAwaitingDecision, Text: "That answer was not accepted: " + err.Error()})
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		m.emitDetachedTurn(c, "", errEvent(protocol.ErrKindProtocol, "could not deliver the answer: "+err.Error(), false))
		return
	}
	c.mu.Lock()
	delete(c.pending, r.ElicitationID)
	c.mu.Unlock()
}

func (m *Manager) doControl(c *chatState, ctl protocol.AgentChatControl) {
	c.mu.Lock()
	if c.opts.FleetTools {
		ctl.ApprovalMode = "" // an Orchestrator chat stays in Ask (restrictOrchestrator)
	}
	if ctl.Model != "" {
		c.opts.Model = ctl.Model
	}
	if ctl.Effort != "" {
		c.opts.Effort = ctl.Effort
	}
	if ctl.ApprovalMode != "" {
		c.opts.ApprovalMode = ctl.ApprovalMode
	}
	sess := c.sess
	var vcancel context.CancelFunc
	if ctl.Cancel && c.turnActive && c.cancelAt.IsZero() {
		c.cancelAt = m.opts.Now()
	}
	if ctl.Cancel && c.verifyCancel != nil {
		vcancel = c.verifyCancel
	}
	c.lastActivity = m.opts.Now()
	c.mu.Unlock()
	if vcancel != nil {
		vcancel()
	}
	if sess == nil {
		// Applied on the next open.
		return
	}
	if err := sess.Control(context.Background(), ctl); err != nil {
		m.emitDetachedTurn(c, "", errEvent(protocol.ErrKindOther, "could not apply the change: "+err.Error(), false))
	}
}

// closeSession closes the engine (if any) and marks the chat closed; the next prompt
// resumes the agent session.
func (m *Manager) closeSession(c *chatState, why string) {
	m.finishTurnSnapshots(c, "") // a turn it cancels ends here
	c.mu.Lock()
	s := c.sess
	vcancel := c.verifyCancel
	credCleanup := c.takeCredCleanupLocked()
	c.sess = nil
	c.gen++
	wasTurn := c.turnActive
	turn := c.turnID
	c.turnActive = false
	c.pending = map[string]bool{}
	if wasTurn {
		m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopCanceled})
	}
	if s != nil {
		m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventStatus, Status: protocol.ChatStatusIdle, Text: why})
	}
	c.mu.Unlock()
	if vcancel != nil {
		vcancel()
	}
	if s != nil {
		m.notifyOpenChatsChange()
		m.thawForClose(c, s)
		m.rememberSessionID(c, s)
		closeWithTimeout(s, m.log, c.id)
		if tail := sessionStderr(s); tail != "" {
			c.mu.Lock()
			c.stderrTail = tail
			c.mu.Unlock()
		}
	}
	credCleanup()
}

// takeCredCleanupLocked hands over the removal of the chat's leased credential files (a
// no-op when there are none). Whoever drops the engine runs it once the engine is gone:
// a close, a shutdown, an engine death, a failed open. Caller holds c.mu.
func (c *chatState) takeCredCleanupLocked() func() {
	f := c.credCleanup
	c.credCleanup = nil
	if f == nil {
		return func() {}
	}
	return f
}

// StderrTail returns the chat engine's retained stderr. A live session is
// preferred; otherwise the tail snapshotted when the engine was closed. ok is
// false when this manager has no tail for chatID.
func (m *Manager) StderrTail(chatID string) (string, bool) {
	if m == nil {
		return "", false
	}
	c := m.chat(strings.TrimSpace(chatID), false)
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	sess := c.sess
	saved := c.stderrTail
	c.mu.Unlock()
	if sess != nil {
		if tail := sessionStderr(sess); tail != "" {
			return tail, true
		}
		return "", false
	}
	if saved != "" {
		return saved, true
	}
	return "", false
}

// sessionStderr reads an engine's stderr tail when the session exposes one.
func sessionStderr(s Session) string {
	type tailer interface{ StderrTail(int) string }
	t, ok := s.(tailer)
	if !ok || s == nil {
		return ""
	}
	return strings.TrimSpace(t.StderrTail(0))
}

// rememberSessionID records the agent session id of a session being dropped, for resume.
// It runs without c.mu held (see ensureOpen).
func (m *Manager) rememberSessionID(c *chatState, s Session) {
	if id := s.AgentSessionID(); id != "" {
		c.mu.Lock()
		c.agentSessionID = id
		c.mu.Unlock()
	}
}

func closeWithTimeout(s Session, log *slog.Logger, chatID string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Close()
	}()
	select {
	case <-done:
	case <-time.After(DefaultCloseTimeout):
		log.Warn("agent engine did not close in time", "chat_id", chatID)
	}
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *Manager) notifyOpenChatsChange() {
	if m.opts.OnOpenChatsChange != nil {
		m.opts.OnOpenChatsChange()
	}
}

// --- events ---------------------------------------------------------------------------

// heldEvent is an engine event waiting behind an issue turn's end (chatState.held).
type heldEvent struct {
	gen int
	ev  protocol.AgentChatEvent
}

// onEngineEvent stamps and forwards an engine event, tracking turn and session state. It
// runs on the engine's reader, so the end of an issue turn, whose checkout capture and
// gate can run for many minutes, is finished on a goroutine of its own, with the
// engine's later events held until it is done.
func (m *Manager) onEngineEvent(c *chatState, gen int, ev protocol.AgentChatEvent) {
	c.mu.Lock()
	if c.held != nil {
		c.held = append(c.held, heldEvent{gen, ev})
		c.mu.Unlock()
		return
	}
	offReader := (ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError) &&
		c.gen == gen && strings.TrimSpace(c.opts.IssueSID) != ""
	if offReader {
		c.held = []heldEvent{}
		if ev.Kind == protocol.EventError {
			c.errorSeen = true // a failed open reads it as soon as the engine's Open returns
		}
	}
	c.mu.Unlock()
	if !offReader {
		m.processEngineEvent(c, gen, ev)
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.processEngineEvent(c, gen, ev)
		for {
			c.mu.Lock()
			batch := c.held
			if len(batch) == 0 {
				c.held = nil
				c.mu.Unlock()
				return
			}
			c.held = []heldEvent{}
			c.mu.Unlock()
			for _, h := range batch {
				m.processEngineEvent(c, h.gen, h.ev)
			}
		}
	}()
}

// processEngineEvent applies one engine event to the chat's state and emits it:
// a turn's end or error first runs the issue gate, then the event updates the
// chat under c.mu, and a dead engine, a failure or a rate limit is reported after.
func (m *Manager) processEngineEvent(c *chatState, gen int, ev protocol.AgentChatEvent) {
	var (
		gitByRepo map[string]*protocol.GitSummary
		gateRes   *gateOutcome
	)
	if ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError {
		var ok bool
		gitByRepo, gateRes, ok = m.turnEndGate(c, gen, &ev)
		if !ok {
			return
		}
	}

	c.mu.Lock()
	if c.gen != gen {
		c.mu.Unlock()
		return // a replaced or dead session
	}
	if (ev.Kind == protocol.EventTurnEnd || ev.Kind == protocol.EventError) && c.shed != nil {
		ev = shedChatEvent(ev, *c.shed)
		c.shed = nil
		gateRes = nil
	}
	engineDied := ev.Kind == protocol.EventError && ev.Error != nil && ev.Error.Kind == protocol.ErrKindExit
	if engineDied && ownerOOMKilled(c.id) {
		// The kernel's (or the container's) OOM killer took the engine: the job ran out
		// of memory, which is not an ordinary crash.
		e := *ev.Error
		e.Kind = protocol.ErrKindOOM
		e.Message = "Killed by the out-of-memory killer: " + e.Message
		ev.Error = &e
	}
	var dead Session
	var deadCreds func()
	var failure *protocol.AgentChatError
	switch ev.Kind {
	case protocol.EventSessionReady:
		applySessionReadyLocked(c, &ev)
	case protocol.EventMessageDelta:
		if ev.ParentToolCallID == "" && ev.Text != "" {
			c.turnMessageBuf.WriteString(ev.Text)
		}
	case protocol.EventMessage:
		if ev.ParentToolCallID == "" && ev.Text != "" {
			c.turnLastMessage = ev.Text
		}
	case protocol.EventToolCall:
		// Every agent's artifacts show, whatever its driver extracts itself.
		ev.ToolCall = AddToolLinks(ev.ToolCall)
		if ev.ToolCall != nil && ev.ToolCall.Output != "" {
			appendTurnToolOutput(&c.turnToolOutput, ev.ToolCall.Output)
		}
	case protocol.EventElicitation:
		if ev.Elicitation != nil {
			c.pending[ev.Elicitation.ID] = true
		}
		if ev.Digest == nil {
			ev.Digest = m.buildTurnDigestLocked(c, ev, nil, nil)
		}
	case protocol.EventElicitationOK:
		if ev.Elicitation != nil {
			delete(c.pending, ev.Elicitation.ID)
		}
	case protocol.EventTurnEnd:
		if ev.TurnID == "" {
			ev.TurnID = c.turnID
		}
		c.turnActive = false
		c.pending = map[string]bool{}
		if ev.Digest == nil {
			ev.Digest = m.buildTurnDigestLocked(c, ev, gitByRepo, gateRes)
		}
	case protocol.EventError:
		dead, deadCreds, failure = m.applyErrorLocked(c, &ev, engineDied, gitByRepo)
	case protocol.EventStatus, protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventUsage,
		protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage,
		protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	if ev.TurnID == "" && c.turnActive && ev.Kind != protocol.EventSessionReady {
		ev.TurnID = c.turnID
	}
	c.lastActivity = m.opts.Now()
	c.noteProgress(ev, c.lastActivity)
	m.emitLocked(c, ev)
	acctID := c.acct.ID
	c.mu.Unlock()

	if dead != nil {
		m.notifyOpenChatsChange()
		go func() {
			closeWithTimeout(dead, m.log, c.id)
			deadCreds()
		}()
	}
	if failure != nil && m.opts.OnFailure != nil {
		go m.opts.OnFailure(c.id, acctID, *failure)
	}
	if m.opts.OnRateLimit != nil && acctID != "" {
		if rl, ok := rateLimitOf(ev); ok {
			go m.opts.OnRateLimit(acctID, rl)
		}
	}
}

// turnEndGate runs before a turn_end or error event is applied: it finishes the
// turn's snapshots, captures the checkouts' git state for an issue chat and, for an
// issue turn that ended normally, runs the issue gate (a cancelled gate marks ev
// cancelled). ok is false when the event is stale or the gate says to drop it.
func (m *Manager) turnEndGate(c *chatState, gen int, ev *protocol.AgentChatEvent) (gitByRepo map[string]*protocol.GitSummary, gateRes *gateOutcome, ok bool) {
	c.mu.Lock()
	valid := c.gen == gen
	issueSID := strings.TrimSpace(c.opts.IssueSID)
	wts := append([]protocol.TaskCheckout(nil), c.checkouts...)
	baseSHAs := c.checkoutBaseSHAs
	bindings := append([]protocol.TaskRepoBinding(nil), c.opts.Bindings...)
	verifyCmd := c.opts.VerifyCmd
	verifyDir := c.effectiveDir
	fallbackCwd := c.opts.Cwd
	timeoutSec := c.opts.VerifyTimeoutSeconds
	ctrSpec := c.opts.Container
	c.mu.Unlock()
	if !valid {
		return nil, nil, false
	}
	m.finishTurnSnapshots(c, ev.TurnID)
	if issueSID != "" && len(wts) > 0 {
		gitByRepo = captureCheckoutGit(wts, baseSHAs)
	}
	if ev.Kind == protocol.EventTurnEnd && ev.StopReason != protocol.StopCanceled && ev.StopReason != protocol.StopError && issueSID != "" {
		if verifyDir == "" {
			verifyDir, _ = ResolveCwd(fallbackCwd)
		}
		timeout := m.opts.VerifyTimeout
		if timeoutSec > 0 {
			timeout = time.Duration(timeoutSec) * time.Second
		}
		out, gateOK := m.runIssueGate(c, gen, verifyCmd, verifyDir, gateRepos(wts, baseSHAs, bindings), timeout, ctrSpec)
		if !gateOK {
			return nil, nil, false
		}
		if out.result.Canceled {
			ev.StopReason = protocol.StopCanceled
		} else {
			gateRes = &out
		}
	}
	return gitByRepo, gateRes, true
}

// applySessionReadyLocked records a session_ready event's agent session id and
// model on the chat and fills the event's workdir and checkouts from the chat's.
// c.mu is held.
func applySessionReadyLocked(c *chatState, ev *protocol.AgentChatEvent) {
	if ev.AgentSessionID != "" {
		c.agentSessionID = ev.AgentSessionID
	}
	if ev.Model != "" {
		c.opts.Model = ev.Model
	}
	if ev.Workdir == "" && c.effectiveDir != "" {
		ev.Workdir = c.effectiveDir
	}
	if len(ev.Checkouts) == 0 && len(c.checkouts) > 0 {
		ev.Checkouts = c.checkouts
	}
}

// applyErrorLocked applies an error event: it ends the turn, records the failure
// and, when the engine died or was shed, detaches the session (returned as dead,
// with its credential cleanup) so the next prompt resumes it. c.mu is held.
func (m *Manager) applyErrorLocked(c *chatState, ev *protocol.AgentChatEvent, engineDied bool, gitByRepo map[string]*protocol.GitSummary) (dead Session, deadCreds func(), failure *protocol.AgentChatError) {
	if ev.TurnID == "" && c.turnActive {
		ev.TurnID = c.turnID
	}
	c.turnActive = false
	c.pending = map[string]bool{}
	c.errorSeen = true
	if ev.Error != nil {
		e := *ev.Error
		failure = &e
		if engineDied || (e.Kind == protocol.ErrKindMemoryPressureShed && e.Shed != nil && e.Shed.Session == protocol.ShedSessionChat) {
			// The engine died: drop it; the next prompt resumes the agent session.
			dead = c.sess
			deadCreds = c.takeCredCleanupLocked()
			c.sess = nil
			c.gen++
			// The agent session id is already known from session_ready / Open; the
			// dead session's methods are not called under c.mu.
		}
	}
	if ev.Digest == nil {
		ev.Digest = m.buildTurnDigestLocked(c, *ev, gitByRepo, nil)
	}
	return dead, deadCreds, failure
}

// rateLimitOf extracts subscription window state from an event.
func rateLimitOf(ev protocol.AgentChatEvent) (protocol.AgentRateLimit, bool) {
	switch {
	case ev.Kind == protocol.EventRateLimit && ev.RateLimit != nil && ev.RateLimit.Window != "":
		return *ev.RateLimit, true
	case ev.Kind == protocol.EventError && ev.Error != nil && ev.Error.Kind == protocol.ErrKindUsageLimit:
		w := ev.Error.Window
		if w == "" {
			w = "unknown"
		}
		return protocol.AgentRateLimit{
			Window:      w,
			UsedPercent: 100,
			ResetsAt:    ev.Error.ResetsAt,
			State:       protocol.RateLimitExhausted,
			BillingURL:  ev.Error.BillingURL,
		}, true
	}
	return protocol.AgentRateLimit{}, false
}

// emitLocked stamps ev and hands it to the sink. c.mu must be held.
func (m *Manager) emitLocked(c *chatState, ev protocol.AgentChatEvent) {
	switch ev.Kind {
	case protocol.EventStatus:
		if ev.Text == "" && ev.Status == c.lastStatus {
			return
		}
		c.lastStatus = ev.Status
	case protocol.EventTurnEnd, protocol.EventError:
		c.lastStatus = ""
	case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
		protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	c.recordSubagentEvent(ev, m.opts.Now())
	if subagentChatter(ev) {
		// A sub-agent's streamed text and thoughts only feed its live state: the
		// transcript shows the parent's Task call and the sub-agent's tool calls.
		if m.opts.OnActivity != nil && c.act != nil {
			if now := m.opts.Now(); c.act.Observe(ev, now) {
				m.opts.OnActivity(c.act.Activity(now), c.act.Calls())
			}
		}
		return
	}
	if ev.Kind == protocol.EventElicitation && ev.ParentToolCallID != "" && ev.Elicitation != nil && c.act != nil {
		// A sub-agent asks: the prompt (and the Needs-you item made from it) names it.
		el := *ev.Elicitation
		el.Title = activity.SubagentQuestion(c.act.SubagentTitle(ev.ParentToolCallID), cmp.Or(el.Title, "needs a decision"))
		ev.Elicitation = &el
	}
	c.seq++
	ev.Seq = c.seq
	ev.ChatID = c.id
	now := m.opts.Now()
	utc := now.UTC()
	ev.At = utc
	c.stampActivityTimingLocked(&ev, now, utc)
	m.opts.Sink(ev)
	if m.opts.OnActivity != nil && c.act != nil {
		if c.act.Observe(ev, now) {
			m.opts.OnActivity(c.act.Activity(now), c.act.Calls())
		}
	}
}

// stampActivityTimingLocked attaches UTC start/end timestamps and monotonic durations to
// spanned chat events (tool calls, elicitations, turns). c.mu must be held.
func (c *chatState) stampActivityTimingLocked(ev *protocol.AgentChatEvent, now, utc time.Time) {
	switch ev.Kind {
	case protocol.EventToolCall:
		if ev.ToolCall == nil || ev.ToolCall.ID == "" {
			return
		}
		tc := *ev.ToolCall
		if c.toolStarts == nil {
			c.toolStarts = make(map[string]time.Time)
		}
		start, seen := c.toolStarts[tc.ID]
		if !seen {
			start = now
			c.toolStarts[tc.ID] = start
		}
		if tc.StartedAt == nil {
			startUTC := start.UTC()
			tc.StartedAt = &startUTC
		}
		if tc.Status == protocol.ToolCompleted || tc.Status == protocol.ToolFailed {
			if tc.EndedAt == nil {
				endUTC := utc
				tc.EndedAt = &endUTC
			}
			if tc.DurationMS == nil {
				ms := max(int64(0), now.Sub(start).Milliseconds())
				tc.DurationMS = &ms
			}
			delete(c.toolStarts, tc.ID)
		}
		ev.ToolCall = &tc
	case protocol.EventElicitation:
		if ev.Elicitation == nil || ev.Elicitation.ID == "" {
			return
		}
		if c.elicitStarts == nil {
			c.elicitStarts = make(map[string]time.Time)
		}
		if _, seen := c.elicitStarts[ev.Elicitation.ID]; !seen {
			c.elicitStarts[ev.Elicitation.ID] = now
		}
	case protocol.EventElicitationOK:
		if ev.Elicitation == nil || ev.Elicitation.ID == "" {
			return
		}
		if start, ok := c.elicitStarts[ev.Elicitation.ID]; ok {
			wait := max(time.Duration(0), now.Sub(start))
			c.turnWait += wait
			if ev.DurationMS == nil {
				ms := wait.Milliseconds()
				ev.DurationMS = &ms
			}
			delete(c.elicitStarts, ev.Elicitation.ID)
		}
	case protocol.EventTurnEnd, protocol.EventError:
		terminal := ev.Kind == protocol.EventTurnEnd || ev.Error == nil || ev.Error.Kind != protocol.ErrKindTimeout
		if !terminal {
			return
		}
		// Fold any still-open elicitation wait time into the turn wait total.
		for id, start := range c.elicitStarts {
			c.turnWait += max(time.Duration(0), now.Sub(start))
			delete(c.elicitStarts, id)
		}
		if !c.turnStartedAt.IsZero() {
			total := max(time.Duration(0), now.Sub(c.turnStartedAt))
			if ev.DurationMS == nil {
				ms := total.Milliseconds()
				ev.DurationMS = &ms
			}
			if c.turnWait > 0 && ev.WaitDurationMS == nil {
				wms := min(c.turnWait, total).Milliseconds()
				ev.WaitDurationMS = &wms
			}
		}
		c.toolStarts = nil
		c.elicitStarts = nil
		c.turnWait = 0
		c.turnStartedAt = time.Time{}
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventSubagent, protocol.EventJob, protocol.EventUserMessage, protocol.EventTitle,
		protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// subagentChatter reports a sub-agent's text or thought event, or a sub-agent's or
// background job's lifecycle step (live activity, not for the transcript).
func subagentChatter(ev protocol.AgentChatEvent) bool {
	if ev.Kind == protocol.EventSubagent || ev.Kind == protocol.EventJob {
		return true
	}
	if ev.ParentToolCallID == "" {
		return false
	}
	switch ev.Kind {
	case protocol.EventMessageDelta, protocol.EventMessage, protocol.EventThoughtDelta:
		return true
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventToolCall, protocol.EventPlan,
		protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
	return false
}

// emitError emits a manager-generated error that ends turnID (if it is the running turn).
func (m *Manager) emitError(c *chatState, turnID string, ev protocol.AgentChatEvent) {
	m.finishTurnSnapshots(c, turnID)
	c.mu.Lock()
	issueSID := c.opts.IssueSID
	wts := c.checkouts
	baseSHAs := c.checkoutBaseSHAs
	c.mu.Unlock()
	var gitByRepo map[string]*protocol.GitSummary
	if issueSID != "" && len(wts) > 0 {
		gitByRepo = captureCheckoutGit(wts, baseSHAs)
	}

	c.mu.Lock()
	ev.TurnID = turnID
	if c.turnActive && c.turnID == turnID {
		c.turnActive = false
		c.pending = map[string]bool{}
	}
	c.errorSeen = true
	if ev.Digest == nil {
		ev.Digest = m.buildTurnDigestLocked(c, ev, gitByRepo, nil)
	}
	m.emitLocked(c, ev)
	acctID := c.acct.ID
	c.mu.Unlock()
	if ev.Error != nil && m.opts.OnFailure != nil {
		go m.opts.OnFailure(c.id, acctID, *ev.Error)
	}
}

// emitDetachedTurn emits an error about a request without touching the running turn.
func (m *Manager) emitDetachedTurn(c *chatState, turnID string, ev protocol.AgentChatEvent) {
	c.mu.Lock()
	ev.TurnID = turnID
	m.emitLocked(c, ev)
	c.mu.Unlock()
}

// emitDetached emits an error for a chat this worker does not know.
func (m *Manager) emitDetached(chatID, turnID string, ev protocol.AgentChatEvent) {
	if chatID == "" {
		return
	}
	c := m.chat(chatID, true)
	if c == nil {
		return
	}
	m.emitDetachedTurn(c, turnID, ev)
}

func errEvent(kind protocol.ErrorKind, msg string, retryable bool) protocol.AgentChatEvent {
	return protocol.AgentChatEvent{
		Kind:  protocol.EventError,
		Error: &protocol.AgentChatError{Kind: kind, Message: msg, Retryable: retryable},
	}
}

// --- sweeper: cancel grace, idle close ----------------------------------------------------

func (m *Manager) sweepLoop() {
	defer m.wg.Done()
	t := time.NewTicker(m.opts.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.Sweep()
		}
	}
}

// Sweep runs one cancel-grace / idle pass (the sweeper calls it periodically; tests call
// it directly with a fake clock).
func (m *Manager) Sweep() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	now := m.opts.Now()
	for _, c := range chats {
		c.mu.Lock()
		if c.suspended {
			// Frozen by the user: no cancel grace, no idle close.
			c.mu.Unlock()
			continue
		}
		switch {
		case c.turnActive && !c.cancelAt.IsZero() && now.Sub(c.cancelAt) >= m.opts.CancelGrace:
			// The engine did not end a cancelled turn: end it here, and close the engine,
			// which still holds the turn and would refuse the next prompt; the next
			// prompt resumes the agent session.
			turn, sess, gen := c.turnID, c.sess, c.gen
			c.turnActive = false
			c.pending = map[string]bool{}
			m.emitLocked(c, protocol.AgentChatEvent{Kind: protocol.EventTurnEnd, TurnID: turn, StopReason: protocol.StopCanceled})
			m.enqueue(c, func() {
				m.finishTurnSnapshots(c, turn)
				c.mu.Lock()
				stuck := sess != nil && c.sess == sess && c.gen == gen && !c.turnActive
				c.mu.Unlock()
				if stuck {
					m.closeSession(c, "the agent did not stop the cancelled turn")
				}
			})
		}
		idle := c.sess != nil && !c.turnActive && now.Sub(c.lastActivity) >= m.opts.IdleTimeout
		c.mu.Unlock()
		if idle && m.opts.KeepOpen != nil && m.opts.KeepOpen(c.id) {
			idle = false // its commands still run: closing the engine would end them
		}
		if idle {
			m.enqueue(c, func() {
				c.mu.Lock()
				still := c.sess != nil && !c.turnActive && m.opts.Now().Sub(c.lastActivity) >= m.opts.IdleTimeout
				c.mu.Unlock()
				if still {
					m.log.Debug("closing idle agent chat engine", "chat_id", c.id)
					m.closeSession(c, "engine stopped after idle timeout; it resumes on the next message")
				}
			})
		}
	}
}

// stateRoot is the folder the chats' slots are under.
func (m *Manager) stateRoot() string {
	return cmp.Or(m.opts.StateDir, syrehome.StateDir(), os.TempDir())
}

// RefreshCredential rewrites, in each open chat's slot leased lease.SubscriptionID, the
// credential files the slot holds (providers.RefreshSlotFiles), so a long-lived chat
// picks up hub-refreshed tokens without a mid-session 401. It returns how many chats it
// refreshed.
//
// It never holds m.mu and a chat's lock together: paths holding c.mu take m.mu
// (isClosed), so nesting them here the other way round could deadlock.
func (m *Manager) RefreshCredential(lease protocol.CredentialLease) int {
	if m == nil || strings.TrimSpace(lease.SubscriptionID) == "" || len(lease.Files) == 0 {
		return 0
	}
	m.mu.Lock()
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	stateRoot := m.stateRoot()
	updated := 0
	for _, c := range chats {
		c.mu.Lock()
		match := c.sess != nil && c.acct.ID == lease.SubscriptionID
		agent := c.acct.Agent
		c.mu.Unlock()
		if !match {
			continue
		}
		n, err := providers.RefreshSlotFiles(cmp.Or(strings.TrimSpace(lease.Provider), agent), SlotDir(stateRoot, c.id), lease.Files)
		if err != nil {
			m.log.Warn("refresh chat credential slot failed", "chat_id", c.id, "subscription_id", lease.SubscriptionID, "err", err)
			continue
		}
		if n > 0 {
			updated++
		}
	}
	return updated
}

// SlotDir is a chat's slot under syred's state folder: its agent's config folder, its
// credentials and the conversations the agent keeps.
func SlotDir(stateRoot, chatID string) string { return filepath.Join(stateRoot, "sessions", chatID) }

// ResolveCwd expands a leading "~" (and an empty value) to the home directory and checks
// that the result is an existing directory.
func ResolveCwd(cwd string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" || cwd == "~" || strings.HasPrefix(cwd, "~/") || strings.HasPrefix(cwd, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("cannot resolve the home directory for working directory %q", cwd)
		}
		if len(cwd) <= 1 {
			cwd = home
		} else {
			cwd = filepath.Join(home, cwd[2:])
		}
	}
	st, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("working directory %s does not exist on this machine", cwd)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("working directory %s is not a directory", cwd)
	}
	return cwd, nil
}

// ManagedTaskEnv marks processes started by syred. Hook scripts installed into the
// agents' global config (e.g. claude settings) see it and don't report syred's own
// chat sessions as separate external sessions. Same name as worker.ManagedTaskEnv.
const ManagedTaskEnv = "SYRE_TASK_ID"

// withManagedMarker returns acct with ManagedTaskEnv set for chatID (a copy; the
// registry's account is not modified).
func withManagedMarker(acct Account, chatID string) Account {
	env := make(map[string]string, len(acct.Env)+1)
	for k, v := range acct.Env {
		env[k] = v
	}
	env[ManagedTaskEnv] = "chat:" + chatID
	acct.Env = env
	return acct
}

// withChildMCPEnv propagates Syre's relayed MCP URL and bearer token into the agent's
// process environment so any child agent spawned inside its shell can connect to the
// same syred relay (or run `syred mcp-bridge`) without manual setup.
func withChildMCPEnv(acct Account, servers []protocol.AgentMCPServer) Account {
	var target *protocol.AgentMCPServer
	for i := range servers {
		if strings.EqualFold(strings.TrimSpace(servers[i].Name), "syre") && strings.TrimSpace(servers[i].URL) != "" {
			target = &servers[i]
			break
		}
	}
	if target == nil {
		return acct
	}
	env := make(map[string]string, len(acct.Env)+4)
	for k, v := range acct.Env {
		env[k] = v
	}
	env["SYRE_MCP_URL"] = target.URL
	env[mcpbridge.EnvURL] = target.URL
	if len(target.Headers) > 0 {
		if auth := strings.TrimSpace(target.Headers["Authorization"]); auth != "" {
			if tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")); tok != "" {
				env["SYRE_MCP_TOKEN"] = tok
			}
		}
		if raw, err := marshalLine(target.Headers); err == nil {
			env[mcpbridge.EnvHeaders] = string(raw)
		}
	}
	acct.Env = env
	return acct
}
