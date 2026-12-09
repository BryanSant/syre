package controller

import (
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/tracker"

	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/mcprelay"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

type wsFrame struct {
	msgType websocket.MessageType
	data    []byte
}

type workerConn struct {
	id     string
	conn   *websocket.Conn
	sendCh chan wsFrame
	cancel context.CancelFunc

	// mcp serves the per-chat MCP requests syred relays over this link (SYR-DTN92).
	mcp *mcprelay.Remote

	// loopback is set when the daemon connected from a loopback address; with name,
	// hostGroup and hostname from its hello, it identifies a daemon on the hub's host.
	loopback                  bool
	name, hostGroup, hostname string
	// hubBase is the hub's URL as a machine that connects out dialed it
	// ("http(s)://host:port"; "" for a link the hub dialed): how that machine reaches the
	// hub's git host.
	hubBase string
	// chatAgents are the agents the daemon runs as agent chats (its hello's chat_agents;
	// read-only after registration): runsAsChat decides from them.
	chatAgents map[string]bool

	mu          sync.Mutex
	activeTasks map[string]bool

	// spool is the daemon's applied-seq state (nil when the daemon does not spool), its
	// last seq at hello, and whether the replay of what it spooled before this connection
	// is done (replayDoneCh closes then).
	spool        *workerSpool
	helloLastSeq uint64
	replayDone   atomic.Bool
	replayDoneCh chan struct{}
	// skew estimates the daemon's clock minus the hub's (hub_skew.go); skewBad is set
	// while it is beyond clockskew.WarnAfter.
	skew    clockskew.Estimator
	skewBad atomic.Bool
	// activeChats are the chats whose turn still runs on the daemon (from hello, or
	// started on this connection while its spool replay is still in flight). Guarded by mu.
	activeChats map[string]bool
	// linkSeq numbers this connection among all the hub's links (fleet.Link.Seq): state a
	// domain keeps per link ends with it.
	linkSeq uint64
	// wg tracks per-connection helper goroutines (writer, linkwatch, spool ack) so
	// ServeWorkerConn waits for them to exit after canceling connCtx.
	wg *sync.WaitGroup
}

// markChatActive records that chatID has a live turn on this connection so a late
// finishReplay -> failInterruptedChats cannot fail a turn started on wc itself.
func (wc *workerConn) markChatActive(chatID string) {
	wc.mu.Lock()
	if wc.activeChats == nil {
		wc.activeChats = map[string]bool{}
	}
	wc.activeChats[chatID] = true
	wc.mu.Unlock()
}

// isChatActive reports whether chatID is running on this connection.
func (wc *workerConn) isChatActive(chatID string) bool {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	return wc.activeChats[chatID]
}

// activeCount returns the number of tasks the worker is running, under wc.mu.
func (wc *workerConn) activeCount() int {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	return len(wc.activeTasks)
}

type browserClient struct {
	user string
	// deviceID is the device credential the socket authenticated with ("" for the
	// recovery key, Tailscale identity or --no-auth); revoking the device closes it.
	deviceID string
	conn     *websocket.Conn
	sendCh   chan wsFrame
	cancel   context.CancelFunc

	ctx context.Context // connection lifetime; also canceled on hub shutdown

	mu       sync.Mutex
	subs     map[string]bool // subscribed task IDs (PTY)
	chatSubs map[string]bool // chat session IDs this client receives events for
	// foreground: the page is visible and focused (its presence reports), so this device
	// shows alerts itself and gets no Web Push (SYR-Z15J6).
	foreground bool
}

// Hub manages connected worker daemons, browser PWA subscribers,
// ref-counted on-demand PTY streaming, task waiters, and stale worker reaping.
type Hub struct {
	// migrating marks tasks a migration is moving (migrate.go); placed remembers the source
	// repositories of the checkouts migrations and machine switches restored.
	migrating migrations
	placed    placedSources
	// switches marks chats a machine switch is moving; sessionMoves are the agent session
	// files in transit (chat_switch.go).
	switches     chatSwitches
	sessionMoves sessionMoves
	// shedCooldown keeps issue runs off a machine that just shed one (guardrails.go).
	shedCooldown shedCooldowns
	// people caches detected display names by login (people.go).
	people peopleNames
	// spend caches API-key accounts' cost (account_spend.go).
	spend spendCache
	// keepers is which machine keeps (probes) each subscription (subscription_keepers.go).
	keepers subscriptionKeepers
	// xai holds Grok accounts' prepaid balances and secretBox seals their management keys
	// (xai_balance.go); xaiBase and xaiHTTP are test seams.
	xai       xaiBalances
	secretBox *secrets.Box
	xaiBase   string
	xaiHTTP   *http.Client
	// estimates caches running sessions' work keys and expected peaks (capacity.go).
	estimates estimateCache
	// stagedImages caches uploaded image attachment bytes briefly until chat.send persists
	// them into chat_images via keepChatImages (SYR-XA8SV).
	stagedImages stagedImageCache
	// trackers syncs external trackers into the work model (tracker_api.go).
	trackers *tracker.Syncer
	// ephemeralChats routes events for short-lived one-shot classifier turns
	// without persisting them to chat_sessions (discovery_classifier.go).
	ephemeralMu    sync.Mutex
	ephemeralChats map[string]chan protocol.AgentChatEvent

	store  store.Store
	logger *slog.Logger

	mu            sync.RWMutex
	workers       map[string]*workerConn
	workerMetrics map[string]*protocol.WorkerMetrics
	clients       map[*browserClient]struct{}
	// revokedDevices are the devices DisconnectDevice closed: a socket that passed its
	// auth check before the revoke but registers after it is closed at registration.
	revokedDevices map[string]struct{}
	// push is the Web Push state (VAPID keys; push.go). publicURL is the hub's public
	// URL, the VAPID contact.
	push            pushState
	pushedQuestions pushQuestions
	publicURL       string
	// listenAddr is the address the hub's HTTP server is bound to (nil: unknown, a test
	// hub); the git host's URL for its own machine is on it.
	listenAddr     func() string
	taskWorker     map[string]string                  // taskID -> workerID
	ptySubs        map[string]map[*browserClient]bool // taskID -> client -> needsSnapshot
	waiters        map[string][]chan store.Task
	rpcWaiters     map[string]chan protocol.Envelope
	chatSessions   map[string]*chatSession  // per-session turn serialization
	agentChats     map[string]*agentChatRT  // agent chat runtime state (seq, MCP token, ask_user)
	loginSessions  map[string]*loginSession // active agent login sessions (loginID -> owner)
	loginPtys      map[string]*loginSession // handover login PTYs (ptyID -> owner)
	harvestWaiters map[string]chan protocol.CredentialHarvestResult
	// autoHarvests are the sign-in detections asked of machines (subscription_detect.go).
	autoHarvests       map[string]autoHarvest
	agentInstalls      agentInstallState
	subscriptionLeases map[string]string // ownerKey ("task:<id>" or "chat:<id>") -> subscription ID
	credRefresherOnce  sync.Once
	// pendingCauses holds the cause of an intervention sent to a worker (cancel, suspend,
	// resume) until the worker reports the resulting status; keyed by task id or "chat:"+id.
	pendingCauses map[string]pendingCause
	// delivery batches fleet events for the orchestrator chat (see delivery.go).
	delivery deliveryState
	// pulse batches actionable autopilot/board triggers for orchestrators (see pulse.go).
	pulse         pulseState
	autopilot     autopilotRuntimeState
	PulseDebounce time.Duration
	pulseNow      func() time.Time
	// operatorCommands de-duplicates worker.operator_command reports by command id.
	operatorCommands seenCommands

	// wake holds desired and reported host wake lock (Keep Awake) state.
	wake hostWakeLocks

	orch *orchestrator.Service

	// Hub lifetime: ctx is canceled by Shutdown; wg tracks background goroutines
	// (scheduler runs, delayed reconciliation checks, chat turns, the reaper).
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool // guarded by mu; set once Shutdown starts so no new goroutines are tracked
	// sockets holds every worker and browser WebSocket, with the connection under it,
	// from its accept to its handler's return (guarded by mu): Shutdown closes each one
	// (hub_sockets.go).
	sockets map[*websocket.Conn]io.Closer

	// Scheduler single-flight: schedMu serializes SchedulePending runs and
	// schedRunning/schedDirty coalesce kicks into at most one queued rerun.
	// identityLocks (worker id → *sync.Mutex) serializes the hellos of one machine
	// identity, so machines reconnecting at once never wait on each other's liveness
	// pings (identityLock). hubIDMu serializes creating the hub's persistent hub_id
	// setting; hubIDCached holds it once read (it never changes while the hub runs).
	identityLocks sync.Map
	hubIDMu       sync.Mutex
	hubIDCached   string

	// transferSigner signs transfer grants (transfer_auth.go); transferSignerLoad, when
	// set, loads it on first use (nil: a key for this process only).
	transferMu         sync.Mutex
	transferSigner     ed25519.PrivateKey
	transferSignerLoad func() ed25519.PrivateKey
	// xfer holds transfer execution state: relay routes and the reachability cache
	// (transfer_exec.go).
	xfer hubTransfers
	// dispatch is the fleet.Dispatcher the factory domains run work on machines
	// through (fleet_dispatch.go); mods are the domains (compose.go); linkSeqs numbers
	// the links.
	dispatch *fleetDispatcher
	mods     modules
	linkSeqs atomic.Uint64

	schedMu sync.Mutex
	// reviewMu serializes review read-modify-writes (reviews.go).
	reviewMu     sync.Mutex
	schedRunning atomic.Bool
	schedDirty   atomic.Bool
	// checkoutSweeping is set while a checkout cleanup sweep runs (issue_checkouts.go).
	checkoutSweeping atomic.Bool

	// Configurable for tests (defaults to 30s timeout, 10s check interval).
	StaleWorkerTimeout time.Duration
	ReapInterval       time.Duration
	// IssueLeaseTTL overrides the issue lease TTL (0 uses controller setting / 10m default).
	IssueLeaseTTL time.Duration
	// VerifyTimeout overrides the issue verification command timeout (0 uses controller setting / 20m default).
	VerifyTimeout time.Duration
	// CheckoutRetention overrides the failed/canceled issue checkout retention period
	// (0 uses checkout_retention_days setting / 7 days default).
	CheckoutRetention time.Duration

	// LinkQuiet and LinkDead override the worker link liveness intervals (linkwatch:
	// ping after 15 s quiet, dead after 45 s silent). Tests shorten them.
	LinkQuiet time.Duration
	LinkDead  time.Duration

	// WakeGrace is how long after a detected hub wake (sleep, SIGSTOP) stale-machine and
	// lost-task actions wait for links to re-attach (2 min); WakeWatchEvery how often the
	// clock is checked (5 s) and WakeAfter the clock jump that counts as a wake (30 s).
	// See hub_wake.go.
	WakeGrace      time.Duration
	WakeWatchEvery time.Duration
	WakeAfter      time.Duration
	sleepWake      wakeGuard

	// spools holds each machine's applied spool state (hub_spool.go), guarded by spoolMu.
	spoolMu sync.Mutex
	spools  map[string]*workerSpool

	// LostTaskGrace is how long a task may be missing from a connected worker's
	// hello/heartbeat active list before the hub treats it as lost. syred
	// re-sends buffered final statuses right after hello, so this must comfortably
	// exceed that flush and a heartbeat round-trip.
	LostTaskGrace time.Duration
	// lostTaskAfter stands in for time.After(LostTaskGrace) when set: a test ends the
	// grace when it chooses rather than racing a wall-clock window.
	lostTaskAfter func(time.Duration) <-chan time.Time

	// ChatTurnTimeout bounds one orchestrator chat turn, including the time it
	// waits behind an earlier turn of the same session (default 15m).
	ChatTurnTimeout time.Duration

	// AskUserTimeout bounds how long the ask_user MCP tool waits (default 30m).
	AskUserTimeout time.Duration
	// hostname returns this machine's hostname (the default orchestrator prefers
	// a worker on the hub's own machine); replaceable in tests.
	hostname func() string
	// chatFleetBackend, when set, serves the fleet tools on per-chat MCP endpoints
	// of chats with fleet_tools.
	chatFleetBackend FleetBackend
	// chatMCP serves a chat's MCP endpoint for a request syred relayed over
	// workerID's link (the Server's serveRelayedChatMCP); nil answers 503.
	chatMCP func(w http.ResponseWriter, r *http.Request, workerID string)
	// startOrchestratorChat creates an Orchestrator chat (the Server's createChat) for a
	// delegated question no live Orchestrator chat can take; nil fails the delegation.
	startOrchestratorChat func(ctx context.Context) (store.ChatSession, error)
	// delegationTargetMu serializes delegationTarget, so concurrent delegations with no
	// chat to take them share the one it starts.
	delegationTargetMu sync.Mutex
	// version is reported by per-chat MCP servers (and is what machines update to).
	version string
	// updates is the self-update state (update.go).
	updates      *updateMgr
	agentUpdates *agentUpdateMgr
	// guests holds guest discovery cache and active guest bootstrap streams (guests.go).
	guests *guestMgr

	// questions is the question queue's in-memory state (questions.go).
	questions questionState
	// activity is the latest activity of every session (activity.go); load is every
	// worker's smoothed load score (load.go).
	activity  activityState
	load      loadState
	admission admissionTracker
	// waiting remembers why the scheduler last left each task or issue waiting
	// (placement_gate.go: noteWaiting).
	waiting waitLog
	metrics metricHistory
	blocks  blockLog
	recent  recentActions
	// transcripts are observed sessions' transcripts being viewed (memory only).
	transcripts   transcriptCache
	pendingAdopts pendingAdoptState
	ports         portsCache
	checkouts     checkoutState
	// retention is the history compaction state (retention.go). RetentionEvery is how
	// often a bounded pass runs (0 disables the loop) after RetentionStartDelay;
	// RetentionBatch and RetentionPause size the batches and the yield between them;
	// retentionNow is the compaction clock. Tests change them before using the hub.
	retention           retentionState
	RetentionEvery      time.Duration
	RetentionStartDelay time.Duration
	RetentionBatch      int
	RetentionPause      time.Duration
	retentionNow        func() time.Time
	// shellPolicy is the dangling-shell remedy state (shell_policy.go), applied every
	// ShellPolicyEvery (0 disables the loop) on the shellNow clock.
	shellPolicy      shellPolicyState
	ShellPolicyEvery time.Duration
	shellNow         func() time.Time

	// Stall handling (stall.go): the record of every agent chat (with the ladder's test
	// override) and the clock (nil: time.Now).
	stalls   stallMonitor
	stallNow func() time.Time
	// StallMinute, when set, is the length of one minute of the stall settings (the
	// e2e suites run the ladder in seconds; StallMinuteEnv); the sweep runs four times
	// per such minute.
	StallMinute time.Duration
	// stallCIPoll overrides how often a CI-checks condition reads the forge (tests).
	stallCIPoll time.Duration
	// KaPath is the ka CLI used to resolve issue references ("" = ka on PATH).
	KaPath string
	// kaShowFn and ghPRFn replace ka/gh in tests.
	kaShowFn func(ctx context.Context, id string) ([]byte, error)
	ghPRFn   func(ctx context.Context, repo, number string) ([]byte, error)
	// restarts is the automatic restart state of hub-started daemons the hub cannot
	// attach to (restart.go); the Server sets it, machine views show it.
	restarts *restartTracker

	// Delivery modes & forge integration (SYR-H50YW). forge may be nil (no forge
	// adapter available → PR modes push and show a compare URL).
	forge             forge.Resolver
	deliverySvc       *FleetService
	DeliveryPollEvery time.Duration
	deliveryNow       func() time.Time

	// directiveNow is the policy-directive clock. The expiry loop reads it from
	// another goroutine, so tests publish a replacement with setDirectiveClock.
	// directiveKick wakes that loop so it re-arms after a create or an end.
	// directiveWarned remembers which directives already got the 5-minute warning
	// (in memory; a restart inside the window may warn again).
	directiveNow     atomic.Pointer[func() time.Time]
	directiveKick    chan struct{}
	directiveWarned  map[string]struct{}
	directiveMu      sync.Mutex
	proposalMu       sync.Mutex // serializes deciding policy proposals: one decision, one directive
	signals          *signals.Store
	issuePresence    *IssuePresence
	progressMu       sync.Mutex
	progressThrottle map[string]time.Time
	taskMCPMu        sync.Mutex
	taskMCP          map[string]*taskMCPEntry
}

// NewHub constructs a Hub backed by store.Store.
func NewHub(st store.Store, logger *slog.Logger) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	hctx, hcancel := context.WithCancel(context.Background())
	h := &Hub{
		ctx:                 hctx,
		cancel:              hcancel,
		store:               st,
		logger:              logger,
		workers:             make(map[string]*workerConn),
		workerMetrics:       make(map[string]*protocol.WorkerMetrics),
		clients:             make(map[*browserClient]struct{}),
		sockets:             make(map[*websocket.Conn]io.Closer),
		taskWorker:          make(map[string]string),
		ptySubs:             make(map[string]map[*browserClient]bool),
		waiters:             make(map[string][]chan store.Task),
		rpcWaiters:          make(map[string]chan protocol.Envelope),
		chatSessions:        make(map[string]*chatSession),
		agentChats:          make(map[string]*agentChatRT),
		hostname:            func() string { h, _ := os.Hostname(); return h },
		StaleWorkerTimeout:  150 * time.Second, // > 2x the longest heartbeat gap (60 s) so idle daemons never false-reap
		ReapInterval:        15 * time.Second,
		LostTaskGrace:       45 * time.Second,
		ChatTurnTimeout:     15 * time.Minute,
		RetentionEvery:      retentionEvery,
		RetentionStartDelay: retentionStartDelay,
		RetentionBatch:      retentionBatch,
		RetentionPause:      retentionPause,
		retentionNow:        time.Now,
		ShellPolicyEvery:    shellPolicyEvery,
		shellNow:            time.Now,
		DeliveryPollEvery:   deliveryPollEvery,
		deliveryNow:         time.Now,
		pulseNow:            time.Now,
		directiveKick:       make(chan struct{}, 1),
		directiveWarned:     map[string]struct{}{},
		issuePresence:       newIssuePresence(),
		progressThrottle:    map[string]time.Time{},
		taskMCP:             map[string]*taskMCPEntry{},
	}
	if st != nil {
		// Slots left marked active by a hub that stopped would keep subscriptions busy.
		if err := st.ResetAllSubscriptionActiveSlots(hctx); err != nil {
			h.logger.Warn("could not reset the subscriptions' active slots", "err", err)
		}
	}
	if sigStore, err := signals.Open(hctx, ":memory:"); err == nil {
		h.signals = sigStore
		sigStore.StartReaper(hctx, signals.DefaultReapInterval, signals.DefaultAckGrace)
	}
	h.setDirectiveClock(time.Now)
	h.questions.init()
	h.dispatch = newFleetDispatcher(h)
	// Machine history: periodic flush, hourly roll-up and retention (load_history.go).
	h.goBackground(h.vitalsLoop)
	// History retention: bounded compaction passes (retention.go).
	h.goBackground(h.retentionLoop)
	// Shells left running by finished sessions: remind, ask or stop (shell_policy.go).
	h.goBackground(h.shellPolicyLoop)
	// Open PR/MR state tracking & review comment feedback (delivery_modes.go).
	h.goBackground(h.deliveryPollLoop)
	// Policy directives: expire at until (one timer, plus a reaper).
	h.goBackground(h.directiveLoop)
	// Web Push: escalate questions that block too long (push_events.go).
	h.goBackground(h.pushQuestionsLoop)
	// External trackers (ka, GitHub Issues, Linear, Jira): pull then push on an interval
	// and after issue changes (docs/design/trackers.md).
	h.trackers = &tracker.Syncer{
		Store:     st,
		Factories: trackerFactories(trackerCreds{h}),
		Logger:    h.logger,
		OnIssue:   func(tk store.Issue) { h.broadcastFleetUpdate(protocol.FleetKindIssue, tk) },
	}
	h.goBackground(h.trackers.Run)
	h.updates = newUpdateMgr(h)
	h.agentUpdates = newAgentUpdateMgr(h)
	h.guests = newGuestMgr(h)
	return h
}

// SetForge injects the forge resolver used by delivery modes (nil = no forge available).
func (h *Hub) SetForge(r forge.Resolver) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.forge = r
}

func (h *Hub) forgeResolver() forge.Resolver {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.forge
}

// SetDeliveryService attaches the FleetService so background PR review-comment polling
// can dispatch follow-up sessions when changes are requested on a PR/MR.
func (h *Hub) SetDeliveryService(svc *FleetService) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deliverySvc = svc
}

func (h *Hub) deliveryService() *FleetService {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.deliverySvc
}

// SetOrchestrator attaches the built-in Orchestrator Chat service to the Hub.
func (h *Hub) SetOrchestrator(o *orchestrator.Service) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.orch = o
}

// warnOnErr logs a write a link or reaper handler could not make: there is no caller to
// return it to, and the state it leaves is what the message names.
func (h *Hub) warnOnErr(err error, msg string, args ...any) {
	if err != nil {
		h.logger.Warn(msg, append(args, "err", err)...)
	}
}

// Close shuts the hub down, waiting up to five seconds for background work to drain.
// Prefer Shutdown when the caller has its own deadline.
func (h *Hub) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.Shutdown(ctx) // only ctx's deadline: Close gives up waiting after five seconds by design
}

// Shutdown stops the hub: it closes every worker and browser WebSocket with
// StatusGoingAway (which syred treats as reconnectable) and then their connections
// (closeSockets), cancels the hub lifetime context (stopping the reaper, scheduler
// runs, pending reconciliation checks and in-flight chat turns), and waits for tracked
// background goroutines and the socket closes to finish. It returns ctx.Err() if ctx
// expires first. Safe to call more than once.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	sockets := maps.Clone(h.sockets)
	h.mu.Unlock()
	// Close frames first: a peer that answers is closed within a round trip, the
	// connection of one that does not is closed after socketCloseGrace.
	socketsClosed := closeSockets(ctx, sockets)
	// Stop any pending delegation timers so they cannot fire after Shutdown.
	h.stopAllDelegationTimers()
	// Keep the in-progress history buckets across a restart.
	h.flushVitals(ctx, true)
	h.flushMetrics(ctx, true)
	h.flushBlocks(ctx)
	h.cancel()
	if st := h.SignalsStore(); st != nil {
		_ = st.Close() // an in-memory database: nothing to lose
	}
	h.closeAllTaskMCP()

	h.mu.Lock()
	workers := make([]*workerConn, 0, len(h.workers))
	for _, wc := range h.workers {
		workers = append(workers, wc)
	}
	clients := make([]*browserClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, wc := range workers {
		wc.cancel()
	}
	for _, c := range clients {
		c.cancel()
	}

	h.mu.RLock()
	chats := make([]*agentChatRT, 0, len(h.agentChats))
	for _, rt := range h.agentChats {
		chats = append(chats, rt)
	}
	h.mu.RUnlock()
	for _, rt := range chats {
		rt.mu.Lock()
		srv := rt.mcpSrv
		rt.mu.Unlock()
		closeMCPServerSessions(srv)
	}

	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		<-socketsClosed
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// goBackground runs fn on a goroutine tracked by the hub WaitGroup, passing the
// hub lifetime context. It returns false (and does not run fn) once Shutdown began.
func (h *Hub) goBackground(fn func(ctx context.Context)) bool {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return false
	}
	h.wg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		fn(h.ctx)
	}()
	return true
}

// ptyTaskCounts returns, per connected machine, the PTY tasks it runs (its heartbeat's
// active tasks and the tasks sent to it since). What occupies a machine's slots is
// slotUse (placement_gate.go), which counts chat-backed work too.
func (h *Hub) ptyTaskCounts() map[string]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	counts := make(map[string]int, len(h.workers))
	for id, wc := range h.workers {
		counts[id] = wc.activeCount()
	}
	return counts
}

// IsWorkerConnected checks if a worker has an active live WebSocket connection.
func (h *Hub) IsWorkerConnected(workerID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.workers[workerID]
	return ok
}

// IsWorkerLocal reports whether the worker is connected from the hub's own machine
// (over loopback or the local socket), so a file it names is a file on this machine.
func (h *Hub) IsWorkerLocal(workerID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	wc, ok := h.workers[workerID]
	return ok && wc.loopback
}

// WorkerMetrics returns the most recently reported metrics for a worker, if any.
func (h *Hub) WorkerMetrics(workerID string) *protocol.WorkerMetrics {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.workerMetrics[workerID]
}
