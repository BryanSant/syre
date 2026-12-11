package controller

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BryanSant/syre/internal/bulkstream"
	"github.com/BryanSant/syre/internal/clockskew"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/forge"
	"github.com/BryanSant/syre/internal/mcprelay"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/coder/websocket"
)

type wsFrame struct {
	msgType websocket.MessageType
	data    []byte
}

type workerConn struct {
	id        string
	conn      *websocket.Conn
	sendCh    chan wsFrame
	cancel    context.CancelFunc
	ctx       context.Context
	transport string
	bulk      *bulkChannel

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
	// agents and version are the agents and the syred version its hello reports
	// (read-only after registration): the hub parts' hello hooks read them.
	agents  []string
	version string

	// size is the machine's cores and memory from its hello and its later facts: what a
	// session's load is a share of (load.go; read with machineSize).
	size atomic.Pointer[machineSize]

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
//
// The hub core's own state is declared here. Every other cluster keeps its state in a
// part struct declared in its own file and embedded below (docs/design/modules.md,
// "Core packages"): field promotion keeps h.<field> working, and NewHub and Shutdown
// call each part's init, start and stop in a fixed order.
type Hub struct {
	sessionMovePart
	subscriptionPart
	placementPart
	pulsePart
	interventionPart
	transferPart
	updatePart
	agentUpdatePart
	guestPart
	questionPart
	observedPart
	stallPart
	directivePart
	retentionPart
	pushPart
	deliveryModePart
	trackerPart
	issueBusPart
	workPart
	taskMCPPart
	ephemeralChatPart
	peoplePart

	// stagedImages caches uploaded image attachment bytes briefly until chat.send persists
	// them into chat_images via keepChatImages (SYR-XA8SV).
	stagedImages stagedImageCache

	store  store.Store
	logger *slog.Logger

	mu            sync.RWMutex
	workers       map[string]*workerConn
	bulkTokens    map[string]*workerConn
	workerMetrics map[string]*protocol.WorkerMetrics
	clients       map[*browserClient]struct{}
	// revokedDevices are the devices DisconnectDevice closed: a socket that passed its
	// auth check before the revoke but registers after it is closed at registration.
	revokedDevices map[string]struct{}
	// listenAddr is the address the hub's HTTP server is bound to (nil: unknown, a test
	// hub); the git host's URL for its own machine is on it.
	listenAddr   func() string
	taskWorker   map[string]string                  // taskID -> workerID
	ptySubs      map[string]map[*browserClient]bool // taskID -> client -> needsSnapshot
	waiters      map[string][]chan store.Task
	rpcWaiters   map[string]chan protocol.Envelope
	chatSessions map[string]*chatSession // per-session turn serialization
	agentChats   map[string]*agentChatRT // agent chat runtime state (seq, MCP token, ask_user)
	// pendingCauses holds the cause of an intervention sent to a worker (cancel, suspend,
	// resume) until the worker reports the resulting status; keyed by task id or "chat:"+id.
	pendingCauses map[string]pendingCause

	// wake holds desired and reported host wake lock (Keep Awake) state.
	wake hostWakeLocks
	// batches tracks coalesced manage_work dispatch barriers (batch_notify).
	batches batchBarrierRegistry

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

	// identityLocks (worker id → *sync.Mutex) serializes the hellos of one machine
	// identity, so machines reconnecting at once never wait on each other's liveness
	// pings (identityLock). hubIDMu serializes creating the hub's persistent hub_id
	// setting; hubIDCached holds it once read (it never changes while the hub runs).
	identityLocks sync.Map
	hubIDMu       sync.Mutex
	hubIDCached   string

	// dispatch is the fleet.Dispatcher the factory domains run work on machines
	// through (fleet_dispatch.go); mods are the domains (compose.go); linkSeqs numbers
	// the links; streams is the unified binary stream endpoint (hub_stream.go).
	dispatch *fleetDispatcher
	streams  *bulkstream.Endpoint
	mods     modules
	linkSeqs atomic.Uint64

	// activity is the latest activity of every session (activity.go).
	activity activityState

	// Configurable for tests (defaults to 30s timeout, 10s check interval).
	StaleWorkerTimeout time.Duration
	ReapInterval       time.Duration

	// LinkQuiet and LinkDead override the worker link liveness intervals (linkwatch:
	// ping after 15 s quiet, dead after 45 s silent). Tests shorten them.
	LinkQuiet time.Duration
	LinkDead  time.Duration

	// BulkIdleTimeout overrides how long an idle uncompressed bulk WebSocket stays open
	// before closing cleanly (default 60 s). Tests shorten it.
	BulkIdleTimeout time.Duration
	// bulkDial opens an uncompressed bulk WebSocket for an attached (ssh/local/guest)
	// worker on demand (wired to Server.attach.dialBulk). ctx is the socket's whole
	// life: ending it ends the connection. The dial bounds its own handshake.
	bulkDial func(ctx context.Context, workerID, token string) (*websocket.Conn, io.Closer, error)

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

	// hostname returns this machine's hostname (the default orchestrator prefers
	// a worker on the hub's own machine); replaceable in tests.
	hostname func() string
	// chatFleetBackend, when set, serves the fleet tools on per-chat MCP endpoints
	// of chats with fleet_tools.
	chatFleetBackend fleetapi.FleetBackend
	// chatTools are the parts' per-chat MCP tools (addChatTools; set in NewHub only).
	chatTools []chatToolProvider
	// chatMCP serves a chat's MCP endpoint for a request syred relayed over
	// workerID's link (the Server's serveRelayedChatMCP); nil answers 503.
	chatMCP func(w http.ResponseWriter, r *http.Request, workerID string)
}

// NewHub constructs a Hub backed by store.Store.
func NewHub(st store.Store, logger *slog.Logger) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	hctx, hcancel := context.WithCancel(context.Background())
	h := &Hub{
		ctx:                hctx,
		cancel:             hcancel,
		store:              st,
		logger:             logger,
		workers:            make(map[string]*workerConn),
		bulkTokens:         make(map[string]*workerConn),
		workerMetrics:      make(map[string]*protocol.WorkerMetrics),
		clients:            make(map[*browserClient]struct{}),
		sockets:            make(map[*websocket.Conn]io.Closer),
		taskWorker:         make(map[string]string),
		ptySubs:            make(map[string]map[*browserClient]bool),
		waiters:            make(map[string][]chan store.Task),
		rpcWaiters:         make(map[string]chan protocol.Envelope),
		chatSessions:       make(map[string]*chatSession),
		agentChats:         make(map[string]*agentChatRT),
		hostname:           func() string { h, _ := os.Hostname(); return h },
		StaleWorkerTimeout: 150 * time.Second, // > 2x the longest heartbeat gap (60 s) so idle daemons never false-reap
		ReapInterval:       15 * time.Second,
		LostTaskGrace:      45 * time.Second,
		ChatTurnTimeout:    15 * time.Minute,
	}
	// The parts register their machine messages and link hooks with the dispatcher in
	// init, so it exists first; their order is the order their hooks run in.
	h.dispatch = newFleetDispatcher(h)
	h.initStreams()
	// A linked machine's version is recorded (update) before the subscriptions it keeps
	// start over and the agents it lacks are installed; a disconnect ends its sign-ins,
	// kept subscriptions, install attempts, then pending adoptions. dispatch_order_test.go
	// pins this order.
	h.updatePart.init(h)
	h.subscriptionPart.init(h)
	h.agentUpdatePart.init(h)
	h.observedPart.init(h)
	// The per-chat MCP tools register in this order too: questions, stall, the work
	// core's issue tools, interventions.
	h.questionPart.init(h)
	h.stallPart.init(h)
	h.workPart.init(h)
	h.interventionPart.init(h)
	h.guestPart.init(h)
	h.transferPart.init(h)
	h.issueBusPart.init(h)
	h.directivePart.init(h)
	h.retentionPart.init()
	h.deliveryModePart.init()
	h.pulsePart.init()
	h.taskMCPPart.init()
	h.trackerPart.init(h)
	h.sessionMovePart.init(h)
	// Background loops, each tracked by the hub WaitGroup.
	h.placementPart.start(h)
	h.retentionPart.start(h)
	h.interventionPart.start(h)
	h.deliveryModePart.start(h)
	h.directivePart.start(h)
	h.pushPart.start(h)
	h.trackerPart.start(h)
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
	// The parts that keep something across a restart flush it while the hub still runs;
	// the rest let go of what they hold once it is canceled.
	h.questionPart.stop(h)
	h.placementPart.stop(ctx, h)
	h.interventionPart.stop(ctx, h)
	h.cancel()
	h.issueBusPart.stop(h)
	h.taskMCPPart.stop(h)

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
