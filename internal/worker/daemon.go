package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/linkwatch"
	"github.com/BryanSant/syre/internal/mcprelay"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/agentpin"
	wblob "github.com/BryanSant/syre/internal/worker/blob"
	"github.com/BryanSant/syre/internal/worker/chat"
	wcheck "github.com/BryanSant/syre/internal/worker/check"
	wdeploy "github.com/BryanSant/syre/internal/worker/deploy"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/hublink"
	"github.com/BryanSant/syre/internal/worker/login"
	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/ownership"
	wpipeline "github.com/BryanSant/syre/internal/worker/pipeline"
	"github.com/BryanSant/syre/internal/worker/procs"
	"github.com/BryanSant/syre/internal/worker/shells"
	wsnapshot "github.com/BryanSant/syre/internal/worker/snapshot"
	"github.com/BryanSant/syre/internal/worker/spool"
)

// Daemon connects outbound to syre, handles reconnects with exponential backoff,
// sends heartbeats, and bridges controller commands to Runner.
type Daemon struct {
	// cfg is fixed after NewDaemon except cfg.Credential, which credMu guards (a
	// re-join replaces it while the daemon runs; see reloadCredential).
	cfg      config.WorkerConfig
	credMu   sync.Mutex
	registry *drivers.Registry
	runner   *Runner
	logger   *slog.Logger

	// selfRemove uninstalls this daemon when the hub removed it (nil: uninstallSelf).
	// It reports whether a service manager will stop the process. Tests replace it.
	selfRemove func(ctx context.Context, hubID string) (stopPending bool, err error)

	sendMu sync.RWMutex
	queues *connQueues // nil while disconnected

	// xfer holds this daemon's transfers in flight (SYR-M32P9): prepared outbox
	// entries, expected transfers, relay sinks and sources.
	xfer transferExec

	// lastFacts caches the most recent machine facts so a reconnect can send
	// worker.hello immediately instead of re-running every probe first.
	factsMu            sync.Mutex
	lastFacts          *protocol.MachineFacts
	factsRun           chan struct{} // closed when the refresh in flight ends (nil: none); factsMu
	cachedCheckouts    []protocol.ReportedCheckout
	checkoutsUpdatedAt time.Time
	// CheckoutCacheTTL bounds how long discovered checkouts are reused between scans (default 2m).
	CheckoutCacheTTL time.Duration
	// Prober gathers machine facts (nil: this host). Tests set StaticProber.
	Prober Prober
	// Vitals, when set, replaces the host's CPU, load and memory readings in heartbeats:
	// tests run syred with fixed vitals, as they do with fixed facts, so the hub's
	// admission never depends on the machine running them.
	Vitals func(*protocol.WorkerMetrics)

	// version is syred's build version, reported as WorkerInfo.Version.
	version string

	// upd is the self-update in progress (daemon_update.go); restartCtx says how this
	// process was started, pendingRestart is the restart an update asked for, and
	// stopRun ends Run so the update can restart the process.
	upd            updater
	agentUpd       agentUpdater
	guestStreams   guestBinaryStreams
	restartCtx     RestartContext
	pendingRestart *selfupdate.Restarter
	stopRun        context.CancelFunc

	// handlers routes the hub's messages to the factory domains' syred sides, which
	// register with it (daemon_modules.go): pipeline runs, artifact uploads, deploys.
	handlers  hublink.Registry
	pipelines *wpipeline.Module
	blobs     *wblob.Uploader
	// downloads fetches blobs from the hub's blob store (a deploy's artifacts).
	downloads *wblob.Downloader
	// snapshots sends chat turns' snapshots to the hub and serves its pulls and restores.
	snapshots *wsnapshot.Module
	// deploys applies the hub's deploys on this machine (Linux).
	deploys *wdeploy.Module
	// checks runs the checks of the services deployed here and reports their changes.
	checks *wcheck.Module

	// spool keeps every hub-bound message that matters on disk until the hub applied it
	// (daemon_spool.go); nil when it could not be opened.
	spool         *spool.Spool
	spoolWarnOnce sync.Once
	spoolKick     chan struct{} // report the spool status now
	// hbKick asks the heartbeat loop for a heartbeat now (a quiet link, a new connection).
	hbKick chan struct{}
	// bgCancel / bgWG stop and join the daemon-wide background loops (heartbeatLoop,
	// spoolDisconnectedLoop) before shutdown closes the outbound spool.
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	// helloAt is when worker.hello was last written on a connection (zero if the last
	// attempt never got that far). Only touched by the Run goroutine.
	helloAt time.Time
	// hubClock estimates the hub's clock against this machine's (daemon_clock.go).
	hubClock hubClock

	// directives is the hub's active policy for this machine (worker.directives).
	dirMu sync.Mutex
	// guard is the machine guardrails (nil until SetGuard: tests run unguarded).
	guard      *guard.Guard
	directives []protocol.WorkerDirective
	// policy is the machine policy the hub pushed with the directives (nil: none).
	policy *protocol.MachinePolicy
	// policyLifts are the rules approved overrides suspend, each until its Until.
	policyLifts []protocol.PolicyLift
	// lastMetrics are the vitals of the last heartbeat: load and free memory for the
	// policy check at admission.
	lastMetrics atomic.Pointer[protocol.WorkerMetrics]

	// Process sampling and attribution (load.go).
	loadOnce sync.Once
	sampler  *procs.Sampler
	attrib   *procs.Attributor
	load     atomic.Pointer[protocol.MachineLoad]
	userIdle userIdleCache
	// termStates is each user terminal's idle/working state (terminal_state.go).
	termStates terminalStates
	// procWatch notices watched daemon processes exiting (procwatch.go).
	procWatch procWatch

	// discovery outlives connections so hook events written while disconnected are
	// delivered after reconnect.
	discovery *SessionDiscovery

	// wake holds the host Keep Awake inhibitor requested by the hub (host.wakelock).
	wake *WakeLockManager

	// activity publishes session activity (chats and PTY tasks) at a bounded rate;
	// taskActivity derives PTY tasks' activity from their telemetry (guarded by taskActMu).
	activity     *activity.Publisher
	taskActMu    sync.Mutex
	taskActivity *activity.Tracker
	// shells counts the shell processes under every hosted session (see daemon_shells.go).
	shells *shells.Tracker
	// ShellInterval overrides DefaultShellInterval (tests).
	ShellInterval time.Duration

	// Agent chat (see daemon_chat.go). They outlive connections.
	accounts           *chat.AccountRegistry
	chat               *chat.Manager
	caps               *chat.Capabilities
	login              *login.Engine
	subscriptionStages subscriptionStageState
	capRefresh         chan struct{} // re-probe and send capabilities
	capPush            chan struct{} // send cached capabilities (chat usage changed)
	usageWake          chan struct{} // an account's usage poll moved: re-arm the usage timer

	// CapabilitiesInterval overrides DefaultCapabilitiesInterval (tests).
	CapabilitiesInterval time.Duration

	// HeartbeatInterval is the live vitals cadence while connected or busy (5 s); FactsInterval
	// the machine facts refresh (5 min). Tests shorten them.
	HeartbeatInterval time.Duration
	FactsInterval     time.Duration
	// metrics samples heartbeat vitals (metrics.go).
	metrics *metricsSampler

	// Link liveness (linkwatch): LinkQuiet and LinkDead override the 15 s / 45 s
	// defaults, WatchEvery how often wake and network changes are checked (5 s), and
	// WatchAddrs replaces the network fingerprint. Tests set them.
	LinkQuiet  time.Duration
	LinkDead   time.Duration
	WatchEvery time.Duration
	WatchAddrs func() (string, error)
	// link keeps the link state for `syred status` and keeps reconnect logs quiet.
	link *linkTracker
	// WakeLockGrace is how long a host wake lock outlives a lost hub connection
	// (DefaultWakeLockGrace when zero).
	WakeLockGrace time.Duration

	// SocketPath overrides LocalSocketPath for the local socket (tests).
	SocketPath string
	// attachMu guards the current attached connection (see daemon_local.go).
	attachMu     sync.Mutex
	attachHubID  string
	attachCancel context.CancelFunc
	attachDone   chan struct{}

	// mcp relays agents' per-chat MCP requests to the hub over the link (daemon_mcp.go).
	mcp *mcprelay.Local
}

// activityKeep is how long a finished session's last activity is kept for re-sending
// after a reconnect.
const activityKeep = time.Hour

// NewDaemon constructs a worker daemon from WorkerConfig.
func NewDaemon(cfg config.WorkerConfig, registry *drivers.Registry, logger *slog.Logger) *Daemon {
	if registry == nil {
		registry = drivers.DefaultRegistry
	}
	if logger == nil {
		logger = slog.Default()
	}
	executil.SetProbeLogger(logger)
	if cfg.Name == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "worker"
		}
		cfg.Name = host
	}
	if cfg.HostGroup == "" {
		cfg.HostGroup = cfg.Name
	}
	stateDir := strings.TrimSpace(cfg.StateDir)
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	cfg.StateDir = stateDir
	// Sweep any orphaned .syre-auth-* directories left behind after a previous SIGKILL/crash.
	if swept := providers.SweepOrphanedSlotDirs(stateDir, os.TempDir()); swept > 0 {
		logger.Info("swept orphaned credential slot directories", "count", swept)
	}
	cfg.WorkerID = WorkerIDFor(cfg)
	if cfg.Credential == "" {
		cfg.Credential, _ = LoadCredential(stateDir, cfg.WorkerID)
	}
	// In-process tests construct WorkerConfig directly and skip LoadWorkerConfig,
	// which is where these env vars are normally applied.
	if len(cfg.AllowedRoots) == 0 {
		if v := os.Getenv("SYRE_ALLOWED_ROOTS"); v != "" {
			cfg.AllowedRoots = config.SplitList(v)
		}
	}
	if len(cfg.CheckoutRoots) == 0 {
		if v := os.Getenv("SYRE_CHECKOUT_ROOTS"); v != "" {
			cfg.CheckoutRoots = config.SplitList(v)
		}
	}

	d := &Daemon{
		cfg:               cfg,
		registry:          registry,
		logger:            logger,
		spoolKick:         make(chan struct{}, 1),
		hbKick:            make(chan struct{}, 1),
		HeartbeatInterval: 5 * time.Second,
		FactsInterval:     5 * time.Minute,
		metrics:           newMetricsSampler(),
		mcp:               mcprelay.NewLocal(),
	}
	transport := "outbound"
	if strings.TrimSpace(cfg.ControllerURL) == "" {
		transport = "local socket"
	}
	d.spool = d.openSpool(cfg)
	d.link = newLinkTracker(logger, LinkStatusPath(d.stateDir(), cfg.WorkerID), cfg.WorkerID, cfg.Name, transport)

	d.activity = activity.NewPublisher(activity.PublisherOptions{
		// A nested agent under a session Syre runs is described by its own conversation
		// when syred reads its agent's store (observed.describe).
		Describe: func(p ownership.ProcRef) (ownership.AgentInfo, bool) {
			if obs := d.observed(); obs != nil {
				return obs.describe(p)
			}
			return ownership.AgentInfo{}, false
		},
		Overdue: func(key string, nodes []protocol.ActivityNode) {
			ids := make([]string, len(nodes))
			for i, n := range nodes {
				ids[i] = n.ID
			}
			logger.Error("nodes whose parent never came: not shown", "session", key, "nodes", ids)
		},
	}, func(a protocol.SessionActivity) {
		d.sendJSON(protocol.MsgSessionActivity, a)
	})
	d.taskActivity = activity.NewTracker(d.activity, nil)
	d.shells = shells.New(shells.Options{})

	d.runner = NewRunner(registry, cfg.Sandbox, cfg.AllowedRoots, RunnerCallbacks{
		OnTaskStatus: func(p protocol.TaskStatusPayload) {
			d.taskActMu.Lock()
			d.taskActivity.Status(p)
			d.taskActMu.Unlock()
			// Statuses are spooled (final ones fsynced at once): they survive a
			// disconnect and a daemon restart.
			d.sendJSON(protocol.MsgTaskStatus, p)
		},
		OnTaskEvent: func(p protocol.TaskEventPayload) {
			d.sendJSON(protocol.MsgTaskEvent, p)
			d.taskActMu.Lock()
			d.taskActivity.Event(p)
			d.taskActMu.Unlock()
		},
		OnOperatorCommand: func(p protocol.OperatorCommandPayload) {
			d.terminalCommand(p)
			d.sendJSON(protocol.MsgOperatorCommand, p)
		},
		OnPtyFrame: func(frameType byte, taskID string, data []byte) {
			frame, err := protocol.EncodeFrame(frameType, taskID, data)
			if err != nil {
				logger.Warn("dropping PTY frame: encode failed", "task_id", taskID, "frame_type", frameType, "err", err)
				return
			}
			// Snapshots are control traffic (never dropped); live data may be dropped.
			d.enqueue(outboundMsg{msgType: websocket.MessageBinary, data: frame, droppable: frameType == protocol.FramePtyData})
		},
	}, logger)
	d.runner.SetLaunchGate(d.agentUpd.beginLaunch)
	d.runner.cloner = d.cloner()

	d.runner.SetMachineName(cfg.Name)
	d.runner.SetScrollbackDir(scrollbackDir(d.stateDir(), cfg.WorkerID))
	d.runner.SetScrollbackBytes(int64(cfg.Scrollback.MaxMB) << 20)

	// Anything descending from syred itself (PTY tasks, chat engines and their helpers)
	// is managed, not an external session.
	if !agentDiscoveryDisabled() {
		self := os.Getpid()
		isManaged := func(pid int) bool { return pid == self || d.runner.IsManagedPID(pid) }
		d.discovery = NewSessionDiscovery("", isManaged, func(p protocol.ExternalSessionPayload) {
			d.sendJSON(protocol.MsgExternalSession, p)
		})
	}

	d.wake = NewWakeLockManager(nil, logger, func(st protocol.HostWakeLockState) {
		d.sendJSON(protocol.MsgHostWakeLockState, st)
	})

	d.initChat()
	d.initLogin()

	if d.discovery != nil {
		// Sessions in the agents' own stores (claude's transcripts), whoever started them.
		self := os.Getpid()
		d.discovery.observed = newObservedSessions(observedConfig{
			ClaudeDirs:   func() []observe.ClaudeDir { return observedClaudeDirs() },
			CodexDirs:    func() []observe.CodexDir { return observedCodexDirs() },
			GrokDirs:     func() []observe.GrokDir { return observedGrokDirs() },
			CopilotDirs:  func() []observe.CopilotDir { return observedCopilotDirs() },
			AgyDirs:      func() []observe.AgyDir { return observedAgyDirs() },
			MuseDirs:     func() []observe.MuseDir { return observedMuseDirs() },
			PiDirs:       func() []observe.PiDir { return observedPiDirs() },
			OpencodeDirs: func() []observe.OpencodeDir { return observedOpencodeDirs() },
			KiroDirs:     func() []observe.KiroDir { return observedKiroDirs() },
			Procs:        osProcTable(),
			IsManaged:    func(pid int) bool { return pid == self || d.runner.IsManagedPID(pid) },
			MayManage: func() bool {
				return len(d.runner.ActiveTaskIDs()) > 0 || len(d.activeChatIDs()) > 0 || d.caps != nil && d.caps.Probing()
			},
			Probing:     func(agent string) bool { return d.caps != nil && d.caps.ProbingAgent(agent) },
			ProbedAt:    func(agent string, t time.Time) bool { return d.caps != nil && d.caps.ProbedAt(agent, t) },
			OffsetsPath: filepath.Join(d.stateDir(), "observed-offsets.json"),
			Logger:      logger,
		}, d.discovery.emitIfChanged)
		d.discovery.sendObserved = func(p protocol.ObservedEvents) { d.sendJSON(protocol.MsgObservedEvents, p) }
	}
	d.attachModules()

	return d
}

// stateDir returns the daemon's state directory (cfg.StateDir, else defaultStateDir).
func (d *Daemon) stateDir() string {
	if dir := strings.TrimSpace(d.cfg.StateDir); dir != "" {
		return dir
	}
	return defaultStateDir()
}

// WakeLock returns the host wake lock manager (useful for testing).
func (d *Daemon) WakeLock() *WakeLockManager {
	return d.wake
}

// shutdown stops every task and chat engine and drops the host wake lock; Run calls it on
// every exit path.
func (d *Daemon) shutdown() {
	_ = d.mcp.Close() // shutting down: its relays end with the process
	d.shutdownLogin()
	d.shutdownChat()
	d.runner.ShutdownAll(15 * time.Second)
	d.wake.Shutdown()
	if d.bgCancel != nil {
		d.bgCancel()
		d.bgWG.Wait()
	}
	if d.spool != nil {
		// After the chats, tasks and background loops stopped: their last events are kept.
		if err := d.spool.Close(); err != nil {
			d.logger.Warn("closing the outbound spool failed; its last records may be lost", "err", err)
		}
	}
}

// SetAllowSandboxShell opts a --sandbox worker in to the unrestricted shell driver.
func (d *Daemon) SetAllowSandboxShell(allow bool) {
	d.runner.SetAllowSandboxShell(allow)
}

// SetVersion records syred's build version for worker.hello. Call before Run.
func (d *Daemon) SetVersion(v string) {
	d.version = v
}

// advertisedAgents lists installed drivers that this worker will actually accept tasks for.
func (d *Daemon) advertisedAgents() []string {
	// A daemon that runs no agent CLI of the host (tests, the e2e suite) advertises none:
	// the hub would ask for their sign-ins, and those are the developer's.
	if agentDiscoveryDisabled() {
		if d.cfg.EnableMockDriver {
			return []string{"mock"}
		}
		return []string{}
	}
	installed := d.registry.DetectInstalled(d.cfg.EnableMockDriver)
	out := make([]string, 0, len(installed))
	for _, a := range installed {
		if d.runner.AgentAllowed(a) {
			out = append(out, a)
		}
	}
	return out
}

// WorkerID returns this daemon's stable identity (the hub's workers.id).
func (d *Daemon) WorkerID() string {
	return d.cfg.WorkerID
}

// Runner returns the underlying task runner (useful for testing).
func (d *Daemon) Runner() *Runner {
	return d.runner
}

// ErrCredentialRequired is returned by Run when the hub requires a machine credential and
// none is saved: retrying cannot succeed until the machine joins.
var ErrCredentialRequired = errors.New("no machine credential: run `syred join <hub-url> <code>`")

// authError reports that the hub refused the WebSocket upgrade (HTTP 401/403).
type authError struct {
	status  int
	credSet bool
	err     error
}

func (e *authError) Error() string {
	if !e.credSet {
		return fmt.Sprintf("hub refused the connection (HTTP %d): %v", e.status, ErrCredentialRequired)
	}
	return fmt.Sprintf("hub rejected this machine's credential (HTTP %d)", e.status)
}

func (e *authError) Unwrap() error {
	if !e.credSet {
		return ErrCredentialRequired
	}
	return e.err
}

// credential is the machine credential presented to the hub ("" if none).
func (d *Daemon) credential() string {
	d.credMu.Lock()
	defer d.credMu.Unlock()
	return d.cfg.Credential
}

// reloadCredential re-reads the saved credential (another process, such as `syred
// join`, may have replaced it) and reports whether it changed.
func (d *Daemon) reloadCredential() bool {
	cred, err := LoadCredential("", d.cfg.WorkerID)
	if err != nil {
		return false
	}
	d.credMu.Lock()
	defer d.credMu.Unlock()
	if cred == d.cfg.Credential {
		return false
	}
	d.cfg.Credential = cred
	return true
}

// Reconnect backoff: 1 s doubling to 30 s, plus up to 25 % jitter, forever.
const (
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// linkConfig is the liveness configuration of every hub link.
func (d *Daemon) linkConfig() linkwatch.Config {
	return linkwatch.Config{QuietAfter: d.LinkQuiet, DeadAfter: d.LinkDead}
}

// errLinkDead reports a link on which nothing arrived for the liveness timeout.
var errLinkDead = errors.New("no traffic from the hub")

// Run runs the reconnect loop until ctx is canceled.
// Active tasks stay alive across transient controller disconnects and are re-adopted on reconnect.
func (d *Daemon) Run(ctx context.Context) error {
	defer d.link.stopped()
	ctx, d.stopRun = context.WithCancel(ctx)
	defer d.stopRun()
	if d.finishPendingRemoval(ctx) {
		d.shutdown()
		return nil
	}
	// Vitals are sampled (and spooled) whether or not a hub is connected.
	bgCtx, bgCancel := context.WithCancel(ctx)
	d.bgCancel = bgCancel
	d.bgWG.Add(2)
	go func() {
		defer d.bgWG.Done()
		d.heartbeatLoop(bgCtx, d.hbKick, linkwatch.New(d.linkConfig(), nil).Config().QuietAfter*4)
	}()
	go func() {
		defer d.bgWG.Done()
		d.spoolDisconnectedLoop(bgCtx)
	}()
	d.bgWG.Go(func() { d.confirmUpdateLoop(bgCtx) })
	// Syre's own disk use for the disk meter, off the heartbeat (syredisk.go).
	d.bgWG.Go(func() { d.syreDiskLoop(bgCtx) })
	// A deploy a stopped syred left half applied goes back to its previous release (and is
	// reported) before the hub could take it for lost.
	d.deploys.Start(ctx)
	// The deployed services' checks run whether or not a hub is connected (check.state is
	// spooled).
	d.bgWG.Go(func() { d.checks.Run(bgCtx) })
	if strings.TrimSpace(d.cfg.ControllerURL) == "" {
		return d.runLocal(ctx)
	}
	// A wake from sleep or a network change drops the link (or the wait for the next
	// attempt) and redials at once with the backoff reset.
	kick := make(chan linkwatch.Change, 1)
	w := &linkwatch.Watcher{Every: d.WatchEvery, Addrs: d.WatchAddrs}
	go w.Watch(ctx, func(c linkwatch.Change) {
		select {
		case kick <- c:
		default:
		}
	})

	backoff := minBackoff
	for {
		if ctx.Err() != nil {
			d.shutdown()
			return ctx.Err()
		}

		d.helloAt = time.Time{}
		attemptAt := time.Now()
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		var redial atomic.Pointer[string]
		attemptDone := make(chan struct{})
		go func() {
			for {
				select {
				case c := <-kick:
					if !c.Predates(attemptAt) {
						continue // this attempt started after the change (the link noticed first)
					}
					r := c.Reason
					redial.Store(&r)
					cancelAttempt()
					return
				case <-attemptDone:
					return
				}
			}
		}()
		err := d.connectAndServe(ctx, attemptCtx)
		close(attemptDone)
		cancelAttempt()
		if ctx.Err() != nil {
			d.shutdown()
			return ctx.Err()
		}
		wasUp := !d.helloAt.IsZero()
		if r := redial.Load(); r != nil {
			err = fmt.Errorf("%s", *r)
			backoff = minBackoff
		}
		// Only an operator removal (4001) stops the daemon. Every other close, including a
		// normal 1000 (superseded connection) and 1013 (try again later: another live
		// connection holds this identity), reconnects with backoff.
		switch websocket.CloseStatus(err) {
		case websocket.StatusCode(protocol.WSCloseWorkerRemoved):
			d.logger.Info("machine was removed from fleet by controller; uninstalling and stopping", "worker_id", d.cfg.WorkerID)
			d.shutdown()
			d.removedByHub(ctx, "")
			return nil
		case websocket.StatusCode(protocol.WSCloseTryAgainLater):
			err = errors.New("the hub asked to retry later (another live connection uses this identity)")
		case websocket.StatusCode(protocol.WSCloseCredentialRevoked):
			// Retry slowly: `syred join` (or the hub, over SSH) saves a new credential,
			// which the next attempt picks up.
			err = errors.New("credential revoked by the hub; re-join: syred join")
			if !d.reloadCredential() {
				backoff = maxBackoff
			}
		}

		var aerr *authError
		if errors.As(err, &aerr) {
			if !aerr.credSet && !d.reloadCredential() {
				// No credential: retrying cannot succeed. Exit with a clear error
				// instead of looping.
				d.logger.Error(aerr.Error())
				d.shutdown()
				return ErrCredentialRequired
			}
			// A revoked or replaced credential: keep retrying at the slowest backoff,
			// re-reading the saved credential (a re-join or re-provision replaces it).
			if aerr.credSet && !d.reloadCredential() {
				err = errors.New(aerr.Error() + "; re-join: syred join")
				backoff = maxBackoff
			}
		}

		// Reset backoff only after a session that got past worker.hello and lasted > 10 s.
		// The timestamp is taken after hello, so a slow or failing 15 s dial never counts
		// as a long session.
		if wasUp && time.Since(d.helloAt) > 10*time.Second {
			backoff = minBackoff
		}

		// Keep a host wake lock through short outages; drop it if the hub stays away.
		d.wake.Disconnected(d.WakeLockGrace)

		sleepDur := backoff + time.Duration(rand.Int64N(int64(backoff/4+1)))
		if redial.Load() != nil {
			sleepDur = 0
		}
		d.link.failed(err, sleepDur)

		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			d.shutdown()
			return ctx.Err()
		case <-timer.C:
			backoff = min(backoff*2, maxBackoff)
		case r := <-kick:
			timer.Stop()
			d.logger.Info(r.Reason + ": redialing now")
			backoff = minBackoff
		}
	}
}

// connectAndServe dials the hub and serves the connection until it ends. daemonCtx
// bounds what outlives the connection; connCtx ends this attempt.
func (d *Daemon) connectAndServe(daemonCtx, connCtx context.Context) error {
	headers := http.Header{}
	cred := d.credential()
	if cred != "" {
		headers.Set("Authorization", "Bearer "+cred)
	}

	lv := linkwatch.New(d.linkConfig(), nil)
	dialCtx, dialCancel := context.WithTimeout(connCtx, 15*time.Second)
	conn, resp, err := websocket.Dial(dialCtx, d.cfg.ControllerURL, &websocket.DialOptions{
		HTTPHeader:     headers,
		OnPingReceived: func(context.Context, []byte) bool { lv.Received(); return true },
		OnPongReceived: func(context.Context, []byte) { lv.Received() },
		// An outbound link crosses a WAN or tailnet: deflate (protocol.LinkCompresses).
		CompressionMode: websocket.CompressionContextTakeover,
	})
	dialCancel()
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return &authError{status: resp.StatusCode, credSet: cred != "", err: err}
		}
		return fmt.Errorf("dial %s: %w", d.cfg.ControllerURL, err)
	}
	return d.serveConn(daemonCtx, connCtx, conn, linkPeer{transport: "outbound", addr: d.cfg.ControllerURL}, lv)
}

// linkPeer describes the other end of a hub link (for logs and `syred status`).
type linkPeer struct {
	transport string // outbound, ssh or local
	addr      string
	hubID     string
}

// serveConn speaks the worker protocol on one hub connection, outbound or attached,
// until it ends. daemonCtx bounds what outlives the connection (tasks it starts);
// connParent ends the connection (a newer attach supersedes an older one). lv tracks the
// link's liveness: the caller wires the connection's ping and pong callbacks to it.
func (d *Daemon) serveConn(daemonCtx, connParent context.Context, conn *websocket.Conn, peer linkPeer, lv *linkwatch.Liveness) error {
	ctx := daemonCtx
	conn.SetReadLimit(20 * 1024 * 1024)
	defer conn.Close(websocket.StatusNormalClosure, "shutdown")
	go PruneScratchAttachments("", AttachmentTTL)

	connCtx, connCancel := context.WithCancel(connParent)
	defer connCancel()

	queues := newConnQueues()
	d.sendMu.Lock()
	d.queues = queues
	d.sendMu.Unlock()
	// The connection's position in the spool, set by the hub's worker.spool.resume.
	sc := newSpoolConn()

	defer func() {
		d.sendMu.Lock()
		if d.queues == queues {
			d.queues = nil
		}
		d.sendMu.Unlock()
	}()

	// Send worker.hello immediately with current capabilities, machine facts, and any active in-flight tasks.
	permMode := protocol.PermissionFullAccess
	if d.cfg.Sandbox {
		permMode = protocol.PermissionSandboxed
	}
	// Cached facts, else the base facts: cheap and local, no external command, so a
	// hanging host tool never delays the hello.
	initialFacts, cached := d.cachedFacts()
	if !cached {
		initialFacts = d.baseFacts(connCtx)
	}
	hello := protocol.WorkerHelloPayload{
		Worker: protocol.WorkerInfo{
			ID:             d.cfg.WorkerID,
			Name:           d.cfg.Name,
			HostGroup:      d.cfg.HostGroup,
			OS:             runtime.GOOS,
			Arch:           runtime.GOARCH,
			Isolation:      d.cfg.Isolation,
			PermissionMode: permMode,
			Agents:         d.advertisedAgents(),
			ChatAgents:     d.chat.Agents(),
			Tags:           d.cfg.Tags,
			Facts:          &initialFacts,
			Version:        d.version,
			Hostname:       osHostname(),
			TransferPubKey: d.transferPubKey(),
		},
		ActiveTasks: d.runner.ActiveTasks(),
		ActiveChats: d.activeChats(),
		Active:      d.handlers.Active(),
	}
	if d.spool != nil {
		first, last := d.spool.Bounds()
		hello.Spool = &protocol.SpoolHello{Epoch: d.spool.Epoch(), FirstSeq: first, LastSeq: last}
	}
	helloBytes, err := protocol.NewEnvelope(protocol.MsgWorkerHello, "", hello)
	if err != nil {
		return err
	}
	if err := conn.Write(connCtx, websocket.MessageText, helloBytes); err != nil {
		return fmt.Errorf("write worker.hello: %w", err)
	}
	lv.Sent()
	d.helloAt = time.Now()
	// Report the host wake lock state right after hello so the hub knows it after every
	// reconnect (the writer below sends queued control messages after hello).
	d.wake.Connected()
	d.sendJSON(protocol.MsgHostWakeLockState, d.wake.State())
	// The hub keeps session activity in memory only: re-send what it may have missed.
	d.activity.Prune(activityKeep)
	for _, a := range d.activity.Snapshot() {
		d.sendJSON(protocol.MsgSessionActivity, a)
	}
	d.linkMCPRelay(connCtx, queues)
	d.handlers.Linked(hubLink{q: queues, done: connCtx.Done()})
	d.link.upHub(peer.transport, peer.addr, peer.hubID)
	// Up and linked to the hub: the binary works, confirm an update at once.
	d.confirmUpdate()
	d.logger.Debug("worker.hello sent",
		"worker_id", d.cfg.WorkerID,
		"agents", hello.Worker.Agents,
		"permission_mode", permMode,
		"active_tasks", len(hello.ActiveTasks),
	)

	// Writer goroutine. It starts after worker.hello has been written; spooled records
	// follow once the hub said where to resume.
	go func() {
		if err := d.writeLoop(connCtx, queues, sc, func(msg outboundMsg) error {
			wCtx, wCancel := context.WithTimeout(connCtx, 10*time.Second)
			defer wCancel()
			if err := conn.Write(wCtx, msg.msgType, msg.data); err != nil {
				return err
			}
			lv.Sent()
			return nil
		}); err != nil && connCtx.Err() == nil {
			d.logger.Debug("write to the hub failed", "err", err)
		}
		connCancel()
	}()

	// Liveness: when this side has been quiet, the heartbeat goroutine sends a vitals
	// heartbeat (the hub pings when it is quiet, so a live hub is always heard from);
	// when nothing arrived for LinkDead, the link is dead.
	var dead atomic.Bool
	d.kickHeartbeat() // the hub learns the active tasks and vitals right after hello
	go lv.Monitor(connCtx, d.kickHeartbeat, func() {
		dead.Store(true)
		connCancel()
	})

	// hello carried cached or base facts; send the probed ones (worker.facts) as soon as
	// the bounded probes finish.
	go func() {
		facts := d.refreshFacts(connCtx)
		if connCtx.Err() == nil {
			d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
		}
	}()

	go d.spoolStatusLoop(connCtx, sc)

	// Agent capabilities, usage included.
	go d.capabilitiesLoop(connCtx)

	// Periodic Machine Facts refresher (keeps cached facts fresh without bloating heartbeats).
	go func() {
		fInt := d.FactsInterval
		if fInt <= 0 {
			fInt = 5 * time.Minute
		}
		ticker := time.NewTicker(fInt)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				facts := d.refreshFacts(connCtx)
				if connCtx.Err() != nil {
					return
				}
				d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
			}
		}
	}()

	// Listening ports every portsEvery (and on request: worker.ports.request).
	go func() {
		ticker := time.NewTicker(portsEvery)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				d.sendPorts(connCtx, "")
			}
		}
	}()

	// Lightweight Hook + Passive Session Discovery (zero blind spots for externally SSH-launched agents).
	if d.discovery != nil {
		go d.discovery.Run(connCtx)
	}

	// Shells under hosted sessions, from the process tree (~1 s).
	go d.shellLoop(connCtx)
	// Every process attributed to its session (5 s while sessions run, 30 s idle).
	go d.loadLoop(connCtx)

	// Read loop
	for {
		msgType, data, err := conn.Read(connCtx)
		if err != nil {
			connCancel()
			if dead.Load() {
				return fmt.Errorf("%w for %s", errLinkDead, lv.Config().DeadAfter)
			}
			return err
		}
		lv.Received()

		switch msgType {
		case websocket.MessageBinary:
			if protocol.IsTransferChunk(data) {
				d.handleTransferChunk(data)
				continue
			}
			if d.handlers.DispatchFrame(connCtx, data) {
				continue
			}
			ft, taskID, payload, decErr := protocol.DecodeFrame(data)
			if decErr != nil {
				d.logger.Warn("invalid binary frame from controller", "err", decErr)
				continue
			}
			if ft == protocol.FramePtyStdin {
				if err := d.runner.WriteStdin(taskID, payload); err != nil {
					if d.login == nil || d.login.WriteStdin(taskID, payload) != nil {
						d.logger.Debug("write stdin failed", "task_id", taskID, "err", err)
					}
				}
			}

		case websocket.MessageText:
			env, decErr := protocol.DecodeEnvelope(data)
			if decErr != nil {
				d.logger.Warn("invalid json frame from controller", "err", decErr)
				continue
			}
			d.observeHub(env.TS, time.Now())
			if d.handleSpoolMessage(sc, env) {
				continue
			}
			d.handleControlMessage(ctx, env)
		}
	}
}

// heartbeatLoop sends vitals heartbeats: every HeartbeatInterval while connected to a hub,
// so its vitals stay live whether or not anything runs (other traffic on the link, such as
// observed sessions' updates, keeps the liveness monitor from asking for one). While
// disconnected it sends while sessions run, when the set of active tasks or chats changed,
// on the tick after they went quiet, and at least every maxIdle. A kick from the liveness
// monitor (a quiet link) sends one at once.
func (d *Daemon) heartbeatLoop(ctx context.Context, kick <-chan struct{}, maxIdle time.Duration) {
	every := d.HeartbeatInterval
	if every <= 0 {
		every = 5 * time.Second
	}
	var lastIDs []string
	var lastChatIDs []string
	var lastAt time.Time
	var lastActive bool
	send := func(ids, chatIDs []string, active bool) {
		now := time.Now()
		m := d.metrics.collect(ctx, active, now)
		if d.Vitals != nil {
			d.Vitals(m)
		}
		if ctx.Err() != nil {
			return
		}
		m.Load = d.load.Load()
		d.lastMetrics.Store(m)
		cores := 0
		if f, ok := d.cachedFacts(); ok {
			cores = f.CPUCores
		}
		d.link.setLoad(LinkLoad{Metrics: m, Cores: cores, Active: d.activeSessionCount(ids)})
		d.sendJSON(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{
			ActiveTaskIDs: ids,
			ActiveChatIDs: chatIDs,
			LoadAvg:       m.LoadAvg,
			Metrics:       m,
			At:            now.UTC(),
			Progress:      d.sessionProgress(),
		})
		lastIDs, lastChatIDs, lastAt = ids, chatIDs, now
	}
	ids := d.runner.ActiveTaskIDs()
	chatIDs := d.activeChatIDs()
	send(ids, chatIDs, d.sessionsActive(ids))
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ids := d.runner.ActiveTaskIDs()
			chatIDs := d.activeChatIDs()
			active := d.sessionsActive(ids)
			// The heartbeat after the last busy one says the sessions went quiet (their
			// progress, for stall handling, is no older than the cadence).
			if d.hubConnected() || active || lastActive || !slices.Equal(ids, lastIDs) || !slices.Equal(chatIDs, lastChatIDs) || time.Since(lastAt) >= maxIdle {
				send(ids, chatIDs, active)
			}
			lastActive = active
		case <-kick:
			ids := d.runner.ActiveTaskIDs()
			chatIDs := d.activeChatIDs()
			send(ids, chatIDs, d.sessionsActive(ids))
		}
	}
}

// hubConnected reports whether the daemon currently has a live hub link.
func (d *Daemon) hubConnected() bool {
	d.sendMu.RLock()
	connected := d.queues != nil
	d.sendMu.RUnlock()
	return connected
}

// activeSessionCount is the tray's "N active": the sessions working on this machine, as
// the hub counts them (slotUse) from what syred sees: its PTY tasks, its chats mid-turn
// or waiting on sub-agents, and the observed sessions that are working. Orchestrator
// chats are not counted.
func (d *Daemon) activeSessionCount(activeTaskIDs []string) int {
	n := len(activeTaskIDs)
	orchestrator := map[string]bool{}
	activeChats := map[string]bool{}
	if d.chat != nil {
		for _, c := range d.chat.Chats() {
			if c.FleetTools {
				orchestrator[c.ChatID] = true
				continue
			}
			if c.TurnActive {
				activeChats[c.ChatID] = true
			}
		}
	}
	if d.activity != nil {
		for _, a := range d.activity.Snapshot() {
			if a.ChatID != "" && !orchestrator[a.ChatID] && a.HasActiveAgents() {
				activeChats[a.ChatID] = true
			}
		}
	}
	n += len(activeChats)
	if d.discovery != nil {
		n += d.discovery.activeObservedCount()
	}
	return n
}

// hasObservedSessions reports whether an agent started outside Syre is running here.
func (d *Daemon) hasObservedSessions() bool {
	return d.discovery != nil && len(d.discovery.observedPIDs()) > 0
}

// loadBusy reports whether the process sampler should run at its busy cadence: Syre's
// sessions have shells, or an observed agent runs (its load is attributed too).
func (d *Daemon) loadBusy() bool {
	return len(d.shellRoots()) > 0 || d.hasObservedSessions()
}

// sessionsActive reports whether Syre's own work is running: a PTY task, an agent chat
// turn, or the commands of a chat between turns. Observed sessions don't count: this
// drives the GPU reading (a subprocess per heartbeat) and the quiet-heartbeat rule, which
// are about Syre's sessions.
func (d *Daemon) sessionsActive(activeTaskIDs []string) bool {
	if len(activeTaskIDs) > 0 {
		return true
	}
	if d.chat == nil {
		return false
	}
	for _, c := range d.chat.Chats() {
		// A chat between turns whose commands still run is live too: its progress
		// goes to the hub at the busy cadence (stall handling).
		if c.TurnActive || d.keepChatOpen(c.ChatID) {
			return true
		}
	}
	return false
}

// sendPorts collects the listening ports and sends them (as the reply to request reqID,
// or unsolicited when reqID is "").
func (d *Daemon) sendPorts(ctx context.Context, reqID string) {
	ports := collectPorts(ctx)
	if ctx.Err() != nil {
		return
	}
	if ports == nil {
		ports = []protocol.ListeningPort{}
	}
	d.sendJSONWithID(protocol.MsgWorkerPorts, reqID, protocol.WorkerPortsPayload{Ports: ports, CollectedAt: time.Now().UTC()})
}

func (d *Daemon) handleControlMessage(daemonCtx context.Context, env protocol.Envelope) {
	if d.mcp.Deliver(env) {
		return
	}
	if d.handleChatMessage(env) {
		return
	}
	if d.handleLoginMessage(env) {
		return
	}
	if d.handleTransferMessage(daemonCtx, env) {
		return
	}
	if d.handleUpdateMessage(env) {
		return
	}
	if d.handleAgentUpdateMessage(env) {
		return
	}
	if d.handleAgentInstallMessage(env) {
		return
	}
	if d.handleGuestMessage(daemonCtx, env) {
		return
	}
	if d.handlers.Dispatch(daemonCtx, env) {
		return
	}
	switch env.Type {
	case protocol.MsgObservedTranscript:
		req, err := protocol.DecodePayload[protocol.ObservedTranscriptRequest](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() {
			res := protocol.ObservedTranscript{ExternalID: req.ExternalID, Reason: "this machine doesn't read observed sessions"}
			if d.discovery != nil && d.discovery.observed != nil {
				res = d.discovery.observed.Transcript(context.Background(), req)
			}
			d.sendJSONWithID(protocol.MsgObservedTranscript, reqID, res)
		}()
	case protocol.MsgObservedToolDetail:
		req, err := protocol.DecodePayload[protocol.ObservedToolDetailRequest](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() {
			res := protocol.ObservedToolDetail{Reason: "this machine doesn't read observed sessions"}
			if obs := d.observed(); obs != nil {
				res = obs.ToolDetail(context.Background(), req)
			}
			d.sendJSONWithID(protocol.MsgObservedToolDetail, reqID, res)
		}()
	case protocol.MsgObservedAdopt:
		req, err := protocol.DecodePayload[protocol.ObservedAdoptRequest](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 45*time.Second)
			defer cancel()
			res := d.handleObservedAdopt(ctx, req)
			d.sendJSONWithID(protocol.MsgObservedAdopt, reqID, res)
		}()
	case protocol.MsgAgentChatRelease:
		req, err := protocol.DecodePayload[protocol.AgentChatReleaseRequest](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 60*time.Second)
			defer cancel()
			res := d.handleChatRelease(ctx, req)
			d.sendJSONWithID(protocol.MsgAgentChatRelease, reqID, res)
		}()
	case protocol.MsgNodeDetail:
		req, err := protocol.DecodePayload[protocol.NodeDetailRequest](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			res := protocol.NodeDetail{NodeID: req.NodeID, Reason: "this machine doesn't track that session's jobs"}
			switch {
			case req.ChatID != "":
				res = d.chatNodeDetail(ctx, req)
			case d.observed() != nil:
				res = d.observed().NodeDetail(ctx, req)
			}
			d.sendJSONWithID(protocol.MsgNodeDetail, reqID, res)
		}()
	case protocol.MsgProcessKill:
		p, err := protocol.DecodePayload[protocol.ProcessKillPayload](env)
		if err != nil {
			return
		}
		reqID := env.ID
		go func() { // the grace period must not stall the read loop
			res := d.killProcess(p, shells.OSKiller())
			d.logger.Info("process kill requested", "pid", p.PID, "name", res.Name, "killed", res.Killed, "forced", res.Forced, "err", res.Error)
			d.sendJSONWithID(protocol.MsgProcessKillResult, reqID, res)
		}()
	case protocol.MsgWorkerDirectives:
		p, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](env)
		if err != nil {
			d.logger.Warn("decode worker.directives failed", "err", err)
			return
		}
		d.setDirectives(p.Directives)
		d.setPolicy(p.Policy)
		d.setPolicyLifts(p.PolicyLifts)
		agentpin.Set(p.AgentPins)

	case protocol.MsgTaskStart:
		p, err := protocol.DecodePayload[protocol.TaskStartPayload](env)
		if err != nil {
			d.logger.Warn("decode task.start failed", "err", err)
			return
		}
		work := protocol.WorkTask
		if p.IssueSID != "" {
			work = protocol.WorkIssue
		}
		if msg := d.admissionRefusal(work, ""); msg != "" {
			d.runner.failTask(p.TaskID, "", msg)
			return
		}
		// Validation and reservation happen here, in message order; checkout creation and
		// the PTY spawn run in a goroutine so the read loop keeps serving stdin, cancel,
		// resize and WebSocket pings during a slow checkout.
		taskID := p.TaskID
		p.MCPServers = d.relayMCPServers("task-"+taskID, p.MCPServers)
		if err := d.runner.StartTaskAsync(daemonCtx, p, func(err error) {
			d.logger.Error("start task failed", "task_id", taskID, "err", err)
		}); err != nil {
			d.logger.Error("start task rejected", "task_id", taskID, "err", err)
		}

	case protocol.MsgWorkerPortsRequest:
		go d.sendPorts(daemonCtx, env.ID)

	case protocol.MsgTransferPeers:
		if p, err := protocol.DecodePayload[protocol.TransferPeersPayload](env); err == nil {
			go d.onTransferPeers(p)
		}
	case protocol.MsgTransferPeerAdd:
		if p, err := protocol.DecodePayload[protocol.TransferPeerAddPayload](env); err == nil {
			go func(reqID string) { d.sendJSONWithID(protocol.MsgTransferPeerAddResult, reqID, d.onTransferPeerAdd(p)) }(env.ID)
		}

	case protocol.MsgWorkerCheckoutsRefresh:
		go func() {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			d.RefreshCheckouts(ctx)
		}()

	case protocol.MsgTaskCancel:
		p, err := protocol.DecodePayload[protocol.TaskCancelPayload](env)
		if err != nil {
			return
		}
		if p.Hangup {
			if err := d.runner.CloseTerminal(p.TaskID); err != nil {
				d.logger.Warn("hang up failed", "task_id", p.TaskID, "err", err)
			}
			break
		}
		grace := time.Duration(protocol.NormalizeStopGraceS(p.GraceS)) * time.Second
		if err := d.runner.CancelTaskWithGrace(p.TaskID, grace); err != nil {
			d.logger.Warn("cancel failed", "task_id", p.TaskID, "err", err)
		}

	case protocol.MsgSessionShellKill:
		if p, err := protocol.DecodePayload[protocol.SessionShellKill](env); err == nil {
			go d.killShells(p)
		}

	case protocol.MsgTaskSuspend, protocol.MsgTaskResume:
		p, err := protocol.DecodePayload[protocol.TaskSuspendPayload](env)
		if err != nil {
			return
		}
		op, verb := d.runner.SuspendTask, "suspend"
		if env.Type == protocol.MsgTaskResume {
			op, verb = d.runner.ResumeTask, "resume"
		}
		if err := op(p.TaskID); err != nil {
			d.logger.Warn(verb+" task failed", "task_id", p.TaskID, "err", err)
			d.sendJSON(protocol.MsgTaskEvent, protocol.TaskEventPayload{TaskID: p.TaskID, Kind: "error", Message: "Could not " + verb + " the task: " + err.Error()})
		}

	case protocol.MsgTaskSteer:
		p, err := protocol.DecodePayload[protocol.TaskSteerPayload](env)
		if err != nil {
			return
		}
		if err := d.runner.SteerTask(p.TaskID, p.InputText, p.AppendNewline); err != nil {
			d.logger.Warn("steer task failed", "task_id", p.TaskID, "err", err)
		}

	case protocol.MsgPtySubscribe:
		p, err := protocol.DecodePayload[protocol.PtySubscribePayload](env)
		if err != nil {
			return
		}
		if !d.runner.SubscribePty(p.TaskID) && d.login != nil {
			d.login.SubscribePty(p.TaskID)
		}

	case protocol.MsgPtyUnsubscribe:
		p, err := protocol.DecodePayload[protocol.PtyUnsubscribePayload](env)
		if err != nil {
			return
		}
		d.runner.UnsubscribePty(p.TaskID)
		if d.login != nil {
			d.login.UnsubscribePty(p.TaskID)
		}

	case protocol.MsgPtyResize:
		p, err := protocol.DecodePayload[protocol.PtyResizePayload](env)
		if err != nil {
			return
		}
		if err := d.runner.ResizePty(p.TaskID, p.Cols, p.Rows); err != nil && d.login != nil {
			_ = d.login.ResizePty(p.TaskID, p.Cols, p.Rows) // neither a task's nor a sign-in's: it already ended
		}

	case protocol.MsgGitInspect:
		p, err := protocol.DecodePayload[protocol.GitInspectRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitInspectRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 10*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgGitInspectResult, reqID, protocol.GitInspectResult{Error: vErr.Error(), Files: []protocol.GitChangedFile{}})
				return
			}
			res, iErr := gitutil.InspectWorkingTree(ctx, dir)
			if iErr != nil {
				d.sendJSONWithID(protocol.MsgGitInspectResult, reqID, protocol.GitInspectResult{Error: iErr.Error(), Files: []protocol.GitChangedFile{}})
				return
			}
			d.sendJSONWithID(protocol.MsgGitInspectResult, reqID, res)
		}(env.ID, p)

	case protocol.MsgGitCommit:
		p, err := protocol.DecodePayload[protocol.GitCommitRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitCommitRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgGitCommitResult, reqID, protocol.GitCommitResult{OK: false, Error: vErr.Error()})
				return
			}
			res, cErr := gitutil.CommitChanges(ctx, dir, req.Message, req.StageAll)
			if cErr != nil {
				d.sendJSONWithID(protocol.MsgGitCommitResult, reqID, protocol.GitCommitResult{OK: false, Error: cErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGitCommitResult, reqID, res)
		}(env.ID, p)

	case protocol.MsgGitInfo:
		p, err := protocol.DecodePayload[protocol.GitInfoRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitInfoRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgGitInfoResult, reqID, protocol.GitInfoResult{Error: vErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGitInfoResult, reqID, gitutil.RepoGitInfo(ctx, dir))
		}(env.ID, p)

	case protocol.MsgGitPush:
		p, err := protocol.DecodePayload[protocol.GitPushRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitPushRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 60*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgGitPushResult, reqID, protocol.GitPushResult{Error: vErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGitPushResult, reqID, gitutil.PushBranch(ctx, dir, req))
		}(env.ID, p)

	case protocol.MsgGitMerge:
		p, err := protocol.DecodePayload[protocol.GitMergeRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitMergeRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 60*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgGitMergeResult, reqID, protocol.GitMergeResult{Error: vErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGitMergeResult, reqID, gitutil.MergeBranch(ctx, dir, req))
		}(env.ID, p)

	case protocol.MsgGitCheckoutCleanup:
		p, err := protocol.DecodePayload[protocol.GitCheckoutCleanupRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.GitCheckoutCleanupRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			// The checkout need not exist (cleanup is idempotent), but its work root must be
			// one syred may work in; RemoveCheckout refuses anything that is not a checkout's
			// directory under a work root's .syre.
			dir := filepath.Clean(gitutil.ExpandHome(req.Workdir))
			l, ok := gitutil.SplitCheckoutPath(dir)
			if !ok {
				d.sendJSONWithID(protocol.MsgGitCheckoutCleanupResult, reqID, protocol.GitCheckoutCleanupResult{OK: false, Error: fmt.Sprintf("%s is not a checkout Syre made", dir)})
				return
			}
			if _, err := gitutil.ValidateWorkdir(l.Root, d.cfg.AllowedRoots); err != nil {
				d.sendJSONWithID(protocol.MsgGitCheckoutCleanupResult, reqID, protocol.GitCheckoutCleanupResult{OK: false, Error: err.Error()})
				return
			}
			if err := gitutil.RemoveCheckout(ctx, dir, true); err != nil {
				d.sendJSONWithID(protocol.MsgGitCheckoutCleanupResult, reqID, protocol.GitCheckoutCleanupResult{OK: false, Error: err.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgGitCheckoutCleanupResult, reqID, protocol.GitCheckoutCleanupResult{OK: true})
		}(env.ID, p)

	case protocol.MsgCheckpointCreate:
		p, err := protocol.DecodePayload[protocol.CheckpointCreateRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.CheckpointCreateRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 10*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgCheckpointCreateResult, reqID, protocol.CheckpointCreateResult{OK: false, Error: vErr.Error()})
				return
			}
			ref, sha, cErr := gitutil.CreateDecisionCheckpoint(ctx, dir, req.QuestionSID)
			if cErr != nil {
				d.sendJSONWithID(protocol.MsgCheckpointCreateResult, reqID, protocol.CheckpointCreateResult{OK: false, Error: cErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgCheckpointCreateResult, reqID, protocol.CheckpointCreateResult{OK: true, Ref: ref, SHA: sha})
		}(env.ID, p)

	case protocol.MsgCheckpointRevert:
		p, err := protocol.DecodePayload[protocol.CheckpointRevertRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.CheckpointRevertRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 15*time.Second)
			defer cancel()
			dir, vErr := gitutil.ValidateWorkdir(req.Workdir, d.cfg.AllowedRoots)
			if vErr != nil {
				d.sendJSONWithID(protocol.MsgCheckpointRevertResult, reqID, protocol.CheckpointRevertResult{OK: false, Error: vErr.Error()})
				return
			}
			if rErr := gitutil.RevertToDecisionCheckpoint(ctx, dir, req.Ref); rErr != nil {
				d.sendJSONWithID(protocol.MsgCheckpointRevertResult, reqID, protocol.CheckpointRevertResult{OK: false, Error: rErr.Error()})
				return
			}
			d.sendJSONWithID(protocol.MsgCheckpointRevertResult, reqID, protocol.CheckpointRevertResult{OK: true})
		}(env.ID, p)

	case protocol.MsgArtifactFetch:
		p, err := protocol.DecodePayload[protocol.ArtifactFetchRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.ArtifactFetchRequest) {
			ctx, cancel := context.WithTimeout(daemonCtx, 20*time.Second)
			defer cancel()
			host := ArtifactHost{AllowedRoots: d.cfg.AllowedRoots}
			if d.chat != nil {
				host.Stderr = d.chat.StderrTail
			}
			if d.runner != nil {
				host.Log = d.runner.TerminalLog
			}
			d.sendJSONWithID(protocol.MsgArtifactFetchResult, reqID, FetchArtifact(ctx, host, req))
		}(env.ID, p)

	case protocol.MsgPtyScrollback:
		p, err := protocol.DecodePayload[protocol.PtyScrollbackRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.PtyScrollbackRequest) {
			d.sendJSONWithID(protocol.MsgPtyScrollback, reqID, d.runner.ScrollbackRange(req))
		}(env.ID, p)

	case protocol.MsgFSList:
		p, err := protocol.DecodePayload[protocol.FSListRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.FSListRequest) {
			d.sendJSONWithID(protocol.MsgFSListResult, reqID, d.handleFSList(req))
		}(env.ID, p)

	case protocol.MsgFSRoots:
		p, err := protocol.DecodePayload[protocol.FSRootsRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.FSRootsRequest) {
			d.sendJSONWithID(protocol.MsgFSRoots, reqID, fsRoots(req))
		}(env.ID, p)

	case protocol.MsgFSRead:
		p, err := protocol.DecodePayload[protocol.FSReadRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.FSReadRequest) {
			d.sendJSONWithID(protocol.MsgFSRead, reqID, fsRead(req, d.cfg.AllowedRoots))
		}(env.ID, p)

	case protocol.MsgFSImage:
		p, err := protocol.DecodePayload[protocol.FSImageRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.FSImageRequest) {
			d.sendJSONWithID(protocol.MsgFSImage, reqID, fsImage(req, d.cfg.AllowedRoots))
		}(env.ID, p)

	case protocol.MsgCheckoutScan:
		p, err := protocol.DecodePayload[protocol.CheckoutScanRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.CheckoutScanRequest) {
			d.sendJSONWithID(protocol.MsgCheckoutScanResult, reqID, d.handleCheckoutScan(req))
		}(env.ID, p)

	case protocol.MsgHostWakeLock:
		p, err := protocol.DecodePayload[protocol.HostWakeLockPayload](env)
		if err != nil {
			d.logger.Warn("decode host.wakelock failed", "err", err)
			return
		}
		// Set reports changes through onChange. Answer explicitly as well so the hub
		// always gets a reply, even when nothing changed (idempotent request).
		before := d.wake.State()
		st := d.wake.Set(p.Enabled, p.Reason)
		if wakeStateEqual(before, st) {
			d.sendJSON(protocol.MsgHostWakeLockState, st)
		}
	case protocol.MsgFileUpload:
		p, err := protocol.DecodePayload[protocol.FileUploadRequest](env)
		if err != nil {
			return
		}
		go func(reqID string, req protocol.FileUploadRequest) {
			d.sendJSONWithID(protocol.MsgFileUploadResult, reqID, d.handleFileUpload(req))
		}(env.ID, p)
	}
}

func (d *Daemon) handleFileUpload(req protocol.FileUploadRequest) protocol.FileUploadResult {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataBase64))
	if err != nil {
		return protocol.FileUploadResult{OK: false, Error: "invalid base64 payload"}
	}
	savedPath, err := SaveScratchAttachment("", req.SessionID, req.Filename, raw)
	if err != nil {
		return protocol.FileUploadResult{OK: false, Error: err.Error()}
	}
	return protocol.FileUploadResult{
		OK:         true,
		RemotePath: savedPath,
		Filename:   SanitizeAttachmentFilename(req.Filename),
		Size:       int64(len(raw)),
	}
}

func (d *Daemon) handleCheckoutScan(req protocol.CheckoutScanRequest) protocol.CheckoutScanResult {
	root := strings.TrimSpace(req.RootPath)
	if root == "" {
		wr, err := peekWorkdirRoot("", d.cfg.AllowedRoots)
		if err != nil {
			return protocol.CheckoutScanResult{Matches: []protocol.CheckoutScanMatch{}, Error: err.Error()}
		}
		root = wr
	}
	validRoot, err := gitutil.ValidateWorkdir(root, d.cfg.AllowedRoots)
	if err != nil {
		return protocol.CheckoutScanResult{RootPath: root, Matches: []protocol.CheckoutScanMatch{}, Error: err.Error()}
	}
	query := strings.ToLower(strings.TrimSpace(req.Query))
	res := protocol.CheckoutScanResult{
		RootPath: validRoot,
		Matches:  []protocol.CheckoutScanMatch{},
	}

	// Syre's checkouts: <root>/.syre/checkouts/<sid>/<repo>.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	checkouts := filepath.Join(validRoot, gitutil.MetaDir, gitutil.CheckoutsDir)
	sids, _ := os.ReadDir(checkouts) // none yet: nothing to list
	for _, sid := range sids {
		if !sid.IsDir() {
			continue
		}
		repos, _ := os.ReadDir(filepath.Join(checkouts, sid.Name())) // gone meanwhile: nothing to list
		for _, repo := range repos {
			path := filepath.Join(checkouts, sid.Name(), repo.Name())
			if !repo.IsDir() || (query != "" && !strings.Contains(strings.ToLower(path), query)) {
				continue
			}
			branch := ""
			if info := gitutil.RepoGitInfo(ctx, path); info.OK {
				branch = info.Branch
			}
			res.Matches = append(res.Matches, protocol.CheckoutScanMatch{
				Path:      path,
				RepoRoot:  gitutil.CheckoutSource(ctx, path),
				Branch:    branch,
				Kind:      protocol.ScanSyreCheckout,
				Removable: true,
			})
		}
	}

	// With a query: other repositories whose name has it (a bounded depth-3 walk that skips
	// heavy vendor dirs and Syre's own tree), never removed by Syre.
	if query != "" {
		const maxDepth = 3
		baseDepth := strings.Count(filepath.Clean(validRoot), string(filepath.Separator))
		// The callback returns no error, so neither does the walk.
		_ = filepath.WalkDir(validRoot, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || !entry.IsDir() {
				return nil //nolint:nilerr // an unreadable entry is skipped
			}
			name := entry.Name()
			if path != validRoot {
				switch name {
				case "node_modules", ".git", "vendor", "target", ".cache", gitutil.MetaDir:
					return filepath.SkipDir
				}
			}
			if path != validRoot && strings.Contains(strings.ToLower(name), query) {
				if _, gitErr := os.Stat(filepath.Join(path, ".git")); gitErr == nil {
					res.Matches = append(res.Matches, protocol.CheckoutScanMatch{Path: path, Kind: protocol.ScanGitRepo})
					return filepath.SkipDir
				}
			}
			if strings.Count(filepath.Clean(path), string(filepath.Separator))-baseDepth >= maxDepth {
				return filepath.SkipDir
			}
			return nil
		})
	}
	sort.Slice(res.Matches, func(i, j int) bool { return res.Matches[i].Path < res.Matches[j].Path })
	if len(res.Matches) > 50 {
		res.Matches = res.Matches[:50]
	}
	return res
}

// normalizeFSListPath expands leading ~ and, on Windows, accepts SCP/MSYS-style
// drive paths such as "/c/Users/Bryan/src" -> "C:\Users\Bryan\src".
func normalizeFSListPath(rawPath, goos, home string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		rawPath = "~"
	}
	if rawPath == "~" || strings.HasPrefix(rawPath, "~/") || (goos == "windows" && strings.HasPrefix(rawPath, `~\`)) {
		if home != "" {
			if rawPath == "~" {
				rawPath = home
			} else {
				rawPath = filepath.Join(home, rawPath[2:])
			}
		}
	}
	if goos == "windows" && len(rawPath) >= 2 && rawPath[0] == '/' &&
		((rawPath[1] >= 'a' && rawPath[1] <= 'z') || (rawPath[1] >= 'A' && rawPath[1] <= 'Z')) &&
		(len(rawPath) == 2 || rawPath[2] == '/') {
		drive := strings.ToUpper(rawPath[1:2]) + ":"
		rest := rawPath[2:]
		if rest == "" || rest == "/" {
			rawPath = drive + `\`
		} else {
			rawPath = drive + strings.ReplaceAll(rest, "/", `\`)
		}
	}
	return rawPath
}

func (d *Daemon) handleFSList(req protocol.FSListRequest) protocol.FSListResult {
	home, _ := os.UserHomeDir()
	rawPath := normalizeFSListPath(req.Path, runtime.GOOS, home)

	// Support type-ahead partial paths (e.g. "/Users/bsant/src/kon" -> dir="/Users/bsant/src", prefix="kon")
	prefix := strings.ToLower(strings.TrimSpace(req.Prefix))
	dirToRead := rawPath
	if info, err := os.Stat(rawPath); err != nil || !info.IsDir() {
		dirToRead = filepath.Dir(rawPath)
		if prefix == "" {
			prefix = strings.ToLower(filepath.Base(rawPath))
		}
	}

	validatedDir, vErr := gitutil.ValidateWorkdir(dirToRead, d.cfg.AllowedRoots)
	if vErr != nil {
		return protocol.FSListResult{Error: vErr.Error(), Entries: []protocol.FSEntry{}}
	}

	dirEntries, err := os.ReadDir(validatedDir)
	if err != nil {
		return protocol.FSListResult{CurrentDir: validatedDir, Error: err.Error(), Entries: []protocol.FSEntry{}}
	}

	showHidden := strings.HasPrefix(prefix, ".")
	var entries []protocol.FSEntry
	for _, de := range dirEntries {
		name := de.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if prefix != "" && !strings.HasPrefix(strings.ToLower(name), prefix) {
			continue
		}
		isDir := de.IsDir()
		fullPath := filepath.Join(validatedDir, name)
		if !isDir && de.Type()&os.ModeSymlink != 0 {
			if st, sErr := os.Stat(fullPath); sErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if req.DirsOnly && !isDir {
			continue
		}
		isGit := false
		if isDir {
			if _, gErr := os.Stat(filepath.Join(fullPath, ".git")); gErr == nil {
				isGit = true
			}
		}
		entries = append(entries, protocol.FSEntry{
			Name:      name,
			Path:      fullPath,
			IsDir:     isDir,
			IsGitRepo: isGit,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		if entries[i].IsGitRepo != entries[j].IsGitRepo {
			return entries[i].IsGitRepo
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	if len(entries) > 80 {
		entries = entries[:80]
	}

	parent := filepath.Dir(validatedDir)
	if parent == validatedDir {
		parent = ""
	}
	return protocol.FSListResult{
		CurrentDir: validatedDir,
		ParentDir:  parent,
		Entries:    entries,
	}
}

func (d *Daemon) sendJSON(msgType string, payload any) {
	d.sendJSONWithID(msgType, "", payload)
}

func (d *Daemon) sendJSONWithID(msgType, id string, payload any) {
	raw, err := protocol.NewEnvelope(msgType, id, payload)
	if err != nil {
		d.logger.Warn("dropping message: encode failed", "type", msgType, "err", err)
		return
	}
	if id == "" {
		if class, ok := d.handlers.SpoolClass(msgType); ok && d.spoolMessage(class, "", raw) {
			return
		}
		if class, key, ok := spoolClass(msgType, payload); ok && d.spoolMessage(class, key, raw) {
			return
		}
	}
	d.enqueue(outboundMsg{msgType: websocket.MessageText, data: raw})
}

// enqueue hands msg to the current connection's queues. It never blocks. While
// disconnected, messages are discarded: everything that matters goes through the spool
// instead (sendJSONWithID), live state is re-sent after worker.hello, and request results
// are meaningless on a new connection.
func (d *Daemon) enqueue(msg outboundMsg) {
	d.sendMu.RLock()
	q := d.queues
	d.sendMu.RUnlock()
	if q == nil {
		return
	}
	q.push(msg)
}

// writeLoop drains the connection in priority order until ctx ends or write fails:
// control messages first, then spooled records (once the hub resumed the connection, in
// seq order: the replay, then live records), then live PTY data.
func (d *Daemon) writeLoop(ctx context.Context, q *connQueues, sc *spoolConn, write func(outboundMsg) error) error {
	var changed <-chan struct{}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if msg, ok := q.popControl(); ok {
			if err := write(msg); err != nil {
				return err
			}
			continue
		}
		if d.spool != nil {
			// Take the change signal before reading, so an append in between wakes us.
			changed = d.spool.Changed()
		}
		if more, err := d.writeSpool(sc, write); err != nil {
			return err
		} else if more {
			continue
		}
		select {
		case msg := <-q.pty:
			if err := write(msg); err != nil {
				return err
			}
			continue
		default:
		}
		resumed := sc.resumed
		if cursor, _, _, _ := sc.position(); cursor != 0 {
			resumed = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-q.signal:
		case <-changed:
		case <-resumed:
		case msg := <-q.pty:
			if err := write(msg); err != nil {
				return err
			}
		}
	}
}

// cachedFacts returns the last collected machine facts, if any.
func (d *Daemon) cachedFacts() (protocol.MachineFacts, bool) {
	d.factsMu.Lock()
	defer d.factsMu.Unlock()
	if d.lastFacts == nil {
		return protocol.MachineFacts{}, false
	}
	return *d.lastFacts, true
}

// discoverCheckouts scans local roots for git checkouts. Tests replace it so unit
// tests do not walk the developer's real ~/src directory.
var discoverCheckouts = gitutil.DiscoverCheckouts

// probeWorkspaceRoots probes well-known $HOME workspace directories at shallow depth.
// Tests replace it so unit tests never walk the developer's real $HOME.
var probeWorkspaceRoots = gitutil.ProbeWorkspaceRoots

const defaultCheckoutCacheTTL = 2 * time.Minute

func (d *Daemon) checkoutRoots() []string {
	return gitutil.DefaultCheckoutRoots(d.cfg.AllowedRoots, d.cfg.CheckoutRoots)
}

// collectCheckouts returns cached checkouts if fresh, or rescans configured roots.
func (d *Daemon) collectCheckouts(ctx context.Context, force bool) []protocol.ReportedCheckout {
	ttl := d.CheckoutCacheTTL
	if ttl <= 0 {
		ttl = defaultCheckoutCacheTTL
	}
	d.factsMu.Lock()
	if !force && !d.checkoutsUpdatedAt.IsZero() && time.Since(d.checkoutsUpdatedAt) < ttl {
		cached := append([]protocol.ReportedCheckout(nil), d.cachedCheckouts...)
		d.factsMu.Unlock()
		return cached
	}
	d.factsMu.Unlock()

	roots := d.checkoutRoots()
	scanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	found := discoverCheckouts(scanCtx, roots, gitutil.DefaultCheckoutMaxDepth)

	d.factsMu.Lock()
	d.cachedCheckouts = found
	d.checkoutsUpdatedAt = time.Now().UTC()
	d.factsMu.Unlock()
	return append([]protocol.ReportedCheckout(nil), found...)
}

// RefreshCheckouts forces an on-demand checkout scan, updates cached facts, and
// publishes worker.facts to the hub if connected.
func (d *Daemon) RefreshCheckouts(ctx context.Context) []protocol.ReportedCheckout {
	found := d.collectCheckouts(ctx, true)
	d.factsMu.Lock()
	var facts protocol.MachineFacts
	if d.lastFacts != nil {
		facts = *d.lastFacts
	} else {
		facts = protocol.MachineFacts{OSName: runtime.GOOS, CPUCores: runtime.NumCPU()}
	}
	facts.Checkouts = found
	facts.CollectedAt = time.Now().UTC()
	d.lastFacts = &facts
	d.factsMu.Unlock()
	d.sendJSON(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
	return found
}
