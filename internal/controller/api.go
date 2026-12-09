package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/firewall"
	"github.com/BryanSant/syre/internal/githost/githostssh"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/transferkey"
	"github.com/BryanSant/syre/internal/worker"
)

// Server wires together HTTP REST API, Browser WS, Worker WS, MCP HTTP, and Embedded PWA.
type Server struct {
	cfgMu   sync.RWMutex
	cfg     config.ControllerConfig
	store   store.Store
	auth    *auth.Manager
	hub     *Hub
	service *FleetService
	orch    *orchestrator.Service
	logger  *slog.Logger
	mux     *http.ServeMux
	handler http.Handler
	version string

	// originPatterns are the extra browser origins allowed besides the request Host.
	originPatterns []string
	// hostname is this machine's name, a Host the hub answers to (hostAllowed).
	hostname     string
	loginLimiter *auth.LoginLimiter
	// pairLimiter and pairGlobal throttle failed pairing-code redemptions per peer and
	// across all peers; loginCodeLimiter and loginCodeGlobal cap CLI login codes per peer and
	// overall, pollLimiter their polls.
	pairLimiter      *auth.LoginLimiter
	pairGlobal       *auth.LoginLimiter
	loginCodeLimiter *auth.WindowLimiter
	loginCodeGlobal  *auth.WindowLimiter
	pollLimiter      *auth.WindowLimiter
	// rotateRecovery persists a rotated recovery key (guarded by cfgMu; devices.go).
	rotateRecovery RecoveryKeyRotator
	inflight       inflightTracker
	// secrets encrypts the LLM API key before it is stored in the database.
	secrets *secrets.Box
	// orchChatMu serializes creation of the default orchestrator chat.
	orchChatMu sync.Mutex
	// boundAddr is the address the HTTP server listens on (SetListenAddr; guarded by cfgMu).
	boundAddr string
	// networkRebinder hot-rebinds the HTTP listener between loopback and all interfaces (network.go).
	networkRebinder NetworkRebinder
	// firewallProbe overrides firewall.Detect in tests (network.go).
	firewallProbe func(port int) *firewall.Status
	// editorStart starts an editor's argv and editorDetect lists the installed editors
	// (nil = openeditor's own; tests replace them; editor_open.go).
	editorStart  func(argv []string) error
	editorDetect func() []openeditor.Installed
	// sshProbes caches whether machines answer over SSH, for remote opens; sshProbeFn
	// replaces the probe in tests (editor_settings.go).
	sshProbes  sshProbeCache
	sshProbeFn func(ctx context.Context, host string) error
	// remoteCopyDir overrides where read-only copies of remote files go (tests).
	remoteCopyDir string
	// launch starts syred on the hub's machine and on SSH hosts (launch.go).
	launch *launcher
	// daemonStatus keeps the answers of machines asked why syred is not running.
	daemonStatus daemonStatusCache
	// discoveryClassifier overrides the optional low-effort LLM classifier in tests (discovery_classifier.go).
	discoveryClassifier        DiscoveryClassifierFunc
	discoveryClassifierTimeout time.Duration
	// machines holds machine-credential state (machine_auth.go).
	machines *machineAuth
	// attach keeps the hub-dialed links to ssh and local machines (transport.go).
	attach *attacher
	// removals guards the pending uninstalls of removed machines (machine_removal.go).
	removals *removals
	// hubKeyFile overrides where the hub's SSH key lives (tests).
	hubKeyFile string
	// forges manages forge detection, encrypted credentials, and OAuth device flows (forges.go).
	forges *forgeManager
	// mcpServers holds the Streamable HTTP MCP servers so Shutdown closes their sessions.
	mcpServers []*mcp.Server
	// gitSSH are the SSH servers of the hosted repos (ServeGitSSH); Shutdown closes them.
	gitSSHMu     sync.Mutex
	gitSSH       []*githostssh.Server
	gitSSHClosed bool
}

// NewServer creates a fully wired Syre controller HTTP handler. Persisted settings are
// applied over the startup config; saved orchestrator settings that fail validation are
// an error.
func NewServer(cfg config.ControllerConfig, st store.Store, logger *slog.Logger, version string) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	// The hub keeps signals.db, its keys and saved sessions next to the database: a
	// relative path would put them wherever the process happens to run.
	if cfg.DBPath != "" && !filepath.IsAbs(cfg.DBPath) {
		return nil, fmt.Errorf("the database path %q is not absolute: the hub never resolves a path against its working directory", cfg.DBPath)
	}
	box, err := loadSecretBox(cfg)
	if err != nil {
		return nil, err
	}
	saved, err := st.GetAllSettings(context.Background())
	if err != nil {
		return nil, fmt.Errorf("read saved settings: %w", err)
	}
	idleDays := deviceIdleDays(saved)
	applySavedOrchestratorSettings(&cfg.Orchestrator, saved, box, logger)
	if err := validateOrchestratorConfig(cfg.Orchestrator); err != nil {
		return nil, fmt.Errorf("invalid saved orchestrator settings: %w", err)
	}
	authMgr := auth.NewManager(auth.Options{
		RecoveryKey:           cfg.RecoveryKey,
		NoAuth:                cfg.NoAuth,
		TrustTailscaleHeaders: cfg.TrustTailscaleHeaders,
		Devices:               st,
		IdleExpiry:            idleDuration(idleDays),
	})
	hub := NewHub(st, logger)
	hub.publicURL = strings.TrimSpace(cfg.PublicURL)
	hub.SetSecretBox(box)
	svc := NewFleetService(st, hub)
	orch := orchestrator.NewService(cfg.Orchestrator, st, svc)
	orch.SetMaxTokens(cfg.Orchestrator.MaxTokens)
	hub.SetOrchestrator(orch)
	hub.SetDeliveryService(svc)

	s := &Server{
		cfg:     cfg,
		store:   st,
		auth:    authMgr,
		hub:     hub,
		service: svc,
		orch:    orch,
		logger:  logger,
		mux:     http.NewServeMux(),
		version: version,

		originPatterns: buildOriginPatterns(cfg),
		hostname:       osHostname(),
		loginLimiter:   auth.NewLoginLimiter(),
		pairLimiter:    auth.NewLoginLimiter(),
		pairGlobal: &auth.LoginLimiter{FreeAttempts: 50, BaseDelay: time.Second, MaxDelay: time.Minute,
			Now: time.Now},
		loginCodeLimiter: auth.NewWindowLimiter(10, time.Minute),
		loginCodeGlobal:  auth.NewWindowLimiter(30, time.Minute),
		pollLimiter:      auth.NewWindowLimiter(120, time.Minute),
		secrets:          box,
		launch:           newLauncher(cfg.SyredHome),
		machines:         newMachineAuth(),
		removals:         &removals{clock: func() time.Time { return time.Now().UTC() }},
		forges:           newForgeManager(cfg.Forges, st, box),
	}
	s.attach = newAttacher(s)
	hub.listenAddr = s.listenAddr
	// The transfer channel's grant key (SYR-DRQAZ) lives next to the database, loaded on
	// first use; without one the hub signs with a key that lasts as long as the process.
	hub.transferSignerLoad = func() ed25519.PrivateKey {
		path := s.transferGrantKeyPath()
		if path == "" {
			return nil
		}
		sk, err := transferkey.LoadOrCreateSigner(path)
		if err != nil {
			logger.Error("transfer grant key unavailable; using a key for this run only", "path", path, "err", err)
			return nil
		}
		return sk
	}
	hub.restarts = newRestartTracker()
	hub.version = version
	hub.chatFleetBackend = serverControlPlane{FleetService: svc}
	hub.chatMCP = s.serveRelayedChatMCP
	hub.startOrchestratorChat = func(ctx context.Context) (store.ChatSession, error) {
		return s.createChat(ctx, createChatRequest{FleetTools: true})
	}
	// Delivery modes (SYR-H50YW) open and merge PRs/MRs through the forge adapters (SYR-QHGWZ).
	hub.SetForge(s.forges.resolver)
	// Ephemeral agent-coordination sub-channel lives in an isolated signals.db alongside syre.db.
	if cfg.DBPath != "" {
		sigPath := filepath.Join(filepath.Dir(cfg.DBPath), "signals.db")
		if sigStore, err := signals.Open(hub.ctx, sigPath); err == nil {
			sigStore.StartReaper(hub.ctx, signals.DefaultReapInterval, signals.DefaultAckGrace)
			hub.SetSignalsStore(sigStore)
		} else {
			logger.Warn("signals.db unavailable; falling back to in-memory signal store", "path", sigPath, "err", err)
		}
	}
	// The factory domains: pipelines, blobs, the event bus (compose.go).
	if err := s.compose(cfg); err != nil {
		return nil, err
	}
	s.registerRoutes()
	s.handler = s.guard(s.mux)
	return s, nil
}

func (s *Server) Hub() *Hub                           { return s.hub }
func (s *Server) Service() *FleetService              { return s.service }
func (s *Server) Orchestrator() *orchestrator.Service { return s.orch }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.inflight.add()
	defer s.inflight.done()
	s.handler.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Health
	s.mux.HandleFunc("GET /api/health", s.handleHealth)

	// Browser Auth
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/auth/me", s.handleMe)
	s.mux.HandleFunc("POST /api/auth/pair", s.handlePair)
	s.mux.HandleFunc("POST /api/auth/device-code", s.handleStartLogin)
	s.mux.HandleFunc("POST /api/auth/device-code/poll", s.handlePollLogin)
	s.mux.Handle("GET /api/auth/device-code/{code}", s.requireBrowserAuth(s.handleGetLogin))
	s.mux.Handle("POST /api/auth/device-code/{code}/approve", s.requireBrowserAuth(s.handleDecideLogin(true)))
	s.mux.Handle("POST /api/auth/device-code/{code}/deny", s.requireBrowserAuth(s.handleDecideLogin(false)))
	s.mux.Handle("POST /api/auth/recovery-key/rotate", s.requireBrowserAuth(s.handleRotateRecoveryKey))
	s.mux.Handle("POST /api/pairing-codes", s.requireBrowserAuth(s.handleCreatePairingCode))
	s.mux.Handle("GET /api/network", s.requireBrowserAuth(s.handleGetNetwork))
	s.mux.Handle("POST /api/network/access", s.requireBrowserAuth(s.handleSetNetworkAccess))
	s.mux.Handle("GET /api/devices", s.requireBrowserAuth(s.handleListDevices))
	s.mux.Handle("POST /api/devices/mcp", s.requireBrowserAuth(s.handleCreateMCPDevice))
	s.mux.Handle("PATCH /api/devices/{id}", s.requireBrowserAuth(s.byRef(ids.Device, s.handleRenameDevice)))
	s.mux.Handle("DELETE /api/devices/{id}", s.requireBrowserAuth(s.byRef(ids.Device, s.handleRevokeDevice)))

	// Fleet & Tasks REST API (protected by browser/token auth)
	s.mux.Handle("GET /api/fleet", s.requireBrowserAuth(s.handleGetFleet))
	s.registerMachineScopeRoutes()
	s.registerWorkspaceFolderRoutes()
	s.registerPeopleRoutes()
	s.registerSubscriptionRoutes()
	s.registerAgentProfileRoutes()
	s.mux.Handle("GET /api/fleet/load", s.requireBrowserAuth(s.handleFleetLoad))
	s.mux.Handle("GET /api/fleet/capacity", s.requireBrowserAuth(s.handleFleetCapacity))
	s.mux.Handle("GET /api/metrics", s.requireBrowserAuth(s.handleMetrics))
	s.mux.Handle("GET /api/policy/report", s.requireBrowserAuth(s.handlePolicyReport))
	s.mux.Handle("GET /api/work-profiles", s.requireBrowserAuth(s.handleWorkProfiles))
	s.mux.Handle("POST /api/workers/{id}/processes/kill", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleKillProcess)))
	s.mux.Handle("POST /api/fleet/fanout", s.requireBrowserAuth(s.handleFleetFanOut))
	s.mux.Handle("DELETE /api/workers/{id}", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleDeleteWorker)))
	s.mux.Handle("GET /api/workers/{id}/facts", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerFacts)))
	s.mux.Handle("GET /api/workers/{id}/ports", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerPorts)))
	s.mux.Handle("PUT /api/workers/{id}/default-shell", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleSetWorkerDefaultShell)))
	s.mux.Handle("PUT /api/workers/{id}/agents-use-git-bash", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleSetWorkerAgentsUseGitBash)))
	s.mux.Handle("GET /api/workers/{id}/policy", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerPolicy)))
	s.mux.Handle("PUT /api/workers/{id}/policy", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleSetWorkerPolicy)))
	s.mux.Handle("POST /api/workers/{id}/meters/preview", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleMetersPreview)))
	s.mux.Handle("PATCH /api/workers/{id}/share", s.requireBrowserAuth(s.byRef(ids.Machine, s.handlePatchWorkerShare)))
	s.mux.Handle("POST /api/workers/local", s.requireBrowserAuth(s.handleAddLocalWorker))
	s.mux.Handle("POST /api/workers/{id}/start", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleStartWorker)))
	s.mux.Handle("GET /api/workers/{id}/daemon", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerDaemon)))

	// Machine credentials and join codes (machine_auth.go). /api/machines/join is
	// authenticated by the join code itself and rate-limited.
	s.mux.HandleFunc("POST /api/machines/join", s.handleMachineJoin)
	s.mux.Handle("POST /api/machines/join-codes", s.requireBrowserAuth(s.handleCreateJoinCode))
	s.mux.Handle("GET /api/machines/join-codes/{id}", s.requireBrowserAuth(s.handleGetJoinCode))
	s.mux.Handle("POST /api/machines/credentials/rotate", s.requireBrowserAuth(s.handleRotateMachineCredentials))
	s.mux.Handle("GET /api/workers/{id}/credential", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetMachineCredential)))
	s.mux.Handle("POST /api/workers/{id}/credential/revoke", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleRevokeMachineCredential)))
	s.mux.Handle("GET /api/setup", s.requireBrowserAuth(s.handleGetSetup))
	s.mux.Handle("POST /api/setup/dismiss", s.requireBrowserAuth(s.handleDismissSetup))
	s.registerWakeLockRoutes()
	s.mux.Handle("GET /api/orchestrator/memory", s.requireBrowserAuth(s.handleListMemory))
	s.mux.Handle("POST /api/orchestrator/memory", s.requireBrowserAuth(s.handleUpsertMemory))
	s.mux.Handle("DELETE /api/orchestrator/memory", s.requireBrowserAuth(s.handleDeleteMemory))
	s.mux.Handle("GET /api/fs/list", s.requireBrowserAuth(s.handleFSList))
	s.mux.Handle("GET /api/ssh/hosts", s.requireBrowserAuth(s.handleSSHHosts))
	s.mux.Handle("POST /api/ssh/bootstrap", s.requireBrowserAuth(s.handleSSHBootstrap))
	s.mux.Handle("GET /api/guests/discover", s.requireBrowserAuth(s.handleDiscoverGuests))
	s.mux.Handle("POST /api/guests/bootstrap", s.requireBrowserAuth(s.handleGuestBootstrap))
	s.mux.Handle("GET /api/usage", s.requireBrowserAuth(s.handleGetUsage))
	s.mux.Handle("GET /api/usage/agents", s.requireBrowserAuth(s.handleAgentUse))
	s.mux.Handle("POST /api/usage/quotas", s.requireBrowserAuth(s.handleUpsertQuotas))
	s.mux.Handle("GET /api/autopilot", s.requireBrowserAuth(s.handleGetAutopilot))
	s.mux.Handle("GET /api/autopilot/policy", s.requireBrowserAuth(s.handleGetAutopilotPolicy))
	s.mux.Handle("PUT /api/autopilot/policy", s.requireBrowserAuth(s.handlePutAutopilotPolicy))
	s.mux.Handle("GET /api/projects", s.requireBrowserAuth(s.handleListProjects))
	s.mux.Handle("POST /api/projects", s.requireBrowserAuth(s.handleCreateProject))
	s.registerDiscoveryRoutes()
	s.mux.Handle("PATCH /api/projects/{id}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleUpdateProject)))
	s.mux.Handle("DELETE /api/projects/{id}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleDeleteProject)))
	s.mux.Handle("GET /api/projects/{id}/autopilot", s.requireBrowserAuth(s.byRef(ids.Project, s.handleGetProjectAutopilot)))
	s.mux.Handle("POST /api/projects/{id}/autopilot", s.requireBrowserAuth(s.byRef(ids.Project, s.handleSetProjectAutopilot)))
	s.mux.Handle("GET /api/projects/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Project, s.handleListProjectRepos)))
	s.mux.Handle("GET /api/repos", s.requireBrowserAuth(s.handleListRepos))
	s.mux.Handle("GET /api/checkouts", s.requireBrowserAuth(http.HandlerFunc(s.handleListCheckouts)))
	s.mux.Handle("GET /api/push", s.requireBrowserAuth(http.HandlerFunc(s.handlePushConfig)))
	s.mux.Handle("POST /api/push/subscriptions", s.requireBrowserAuth(http.HandlerFunc(s.handlePushSubscribe)))
	s.mux.Handle("DELETE /api/push/subscriptions", s.requireBrowserAuth(http.HandlerFunc(s.handlePushUnsubscribe)))
	s.mux.Handle("PUT /api/push/prefs", s.requireBrowserAuth(http.HandlerFunc(s.handlePushPrefs)))
	s.mux.Handle("POST /api/push/test", s.requireBrowserAuth(http.HandlerFunc(s.handlePushTest)))
	s.mux.Handle("GET /api/placement/rules", s.requireBrowserAuth(http.HandlerFunc(s.handleListPlacementRules)))
	s.mux.Handle("POST /api/placement/rules", s.requireBrowserAuth(http.HandlerFunc(s.handleCreatePlacementRule)))
	s.mux.Handle("POST /api/placement/rules/{id}/end", s.requireBrowserAuth(http.HandlerFunc(s.handleEndPlacementRule)))
	s.mux.Handle("GET /api/placement/log", s.requireBrowserAuth(http.HandlerFunc(s.handlePlacementLog)))
	s.mux.Handle("POST /api/placement/explain", s.requireBrowserAuth(http.HandlerFunc(s.handleExplainPlacement)))
	s.mux.Handle("POST /api/projects/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Project, s.handleCreateProjectRepo)))
	s.mux.Handle("PATCH /api/projects/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleUpdateProjectRepo)))
	s.mux.Handle("DELETE /api/projects/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Project, s.handleDeleteProjectRepo)))
	s.mountModules()
	s.mountGitHost()
	s.mountRegistry()
	s.mux.Handle("GET /api/issues", s.requireBrowserAuth(s.handleListIssues))
	s.mux.Handle("POST /api/issues", s.requireBrowserAuth(s.handleCreateIssue))
	s.mux.Handle("GET /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssue)))
	s.mux.Handle("PATCH /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleUpdateIssue)))
	s.mux.Handle("DELETE /api/issues/{id}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleDeleteIssue)))
	s.mux.Handle("GET /api/issues/{id}/rollup", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssueRollup)))
	s.mux.Handle("GET /api/issues/{id}/packet", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssuePacket)))
	s.mux.Handle("GET /api/issues/{id}/inspect", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleGetIssueInspect)))
	s.mux.Handle("GET /api/issues/{id}/comments", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueComments)))
	s.mux.Handle("GET /api/issues/{id}/attempts", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueAttempts)))
	s.mux.Handle("POST /api/issues/{id}/comments", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleCreateIssueComment)))
	s.mux.Handle("GET /api/issues/{id}/edges", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueEdges)))
	s.mux.Handle("POST /api/issues/{id}/edges", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleAddIssueEdge)))
	s.mux.Handle("DELETE /api/issues/{id}/edges/{blockerId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveIssueEdge)))
	s.mux.Handle("GET /api/issues/{id}/repos", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListIssueRepoBindings)))
	s.mux.Handle("PUT /api/issues/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handlePutIssueRepoBinding)))
	s.mux.Handle("GET /api/projects/{id}/trackers", s.requireBrowserAuth(s.byRef(ids.Project, s.handleListTrackers)))
	s.mux.Handle("POST /api/projects/{id}/trackers", s.requireBrowserAuth(s.byRef(ids.Project, s.handleCreateTracker)))
	s.mux.Handle("PATCH /api/trackers/{id}", s.requireBrowserAuth(s.handleUpdateTracker))
	s.mux.Handle("DELETE /api/trackers/{id}", s.requireBrowserAuth(s.handleDeleteTracker))
	s.mux.Handle("POST /api/trackers/{id}/sync", s.requireBrowserAuth(s.handleSyncTracker))
	s.mux.Handle("DELETE /api/issues/{id}/repos/{repoId}", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveIssueRepoBinding)))
	s.mux.Handle("GET /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleListExternalRefs)))
	s.mux.Handle("POST /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handlePutExternalRef)))
	s.mux.Handle("DELETE /api/issues/{id}/refs", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRemoveExternalRef)))
	s.mux.Handle("POST /api/issues/{id}/requeue", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleRequeueIssue)))
	s.mux.Handle("POST /api/issues/{id}/cancel", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleCancelIssue)))
	s.mux.Handle("POST /api/issues/{id}/steer", s.requireBrowserAuth(s.byRef(ids.Issue, s.handleSteerIssue)))
	s.mux.Handle("GET /api/queue", s.requireBrowserAuth(s.handleQueue))
	s.mux.Handle("POST /api/queue/reorder", s.requireBrowserAuth(s.handleQueueReorder))
	s.mux.Handle("GET /api/sessions/defaults", s.requireBrowserAuth(s.handleSessionDefaults))
	s.mux.Handle("GET /api/settings", s.requireBrowserAuth(s.handleGetSettings))
	s.mux.Handle("PUT /api/settings", s.requireBrowserAuth(s.handleUpdateSettings))
	s.registerUpdateRoutes()
	s.registerAgentUpdateRoutes()
	s.registerForgeRoutes()
	s.mux.Handle("GET /api/git/inspect", s.requireBrowserAuth(s.handleGitInspect))
	s.mux.Handle("POST /api/git/commit", s.requireBrowserAuth(s.handleGitCommit))
	s.mux.Handle("POST /api/git/checkout/cleanup", s.requireBrowserAuth(s.handleGitCheckoutCleanup))
	s.mux.Handle("GET /api/tasks", s.requireBrowserAuth(s.handleListTasks))
	s.mux.Handle("POST /api/tasks", s.requireBrowserAuth(s.handleCreateTask))
	s.mux.Handle("GET /api/tasks/{id}", s.requireBrowserAuth(s.byRef(ids.Task, s.handleGetTask)))
	s.mux.Handle("POST /api/tasks/{id}/steer", s.requireBrowserAuth(s.byRef(ids.Task, s.handleSteerTask)))
	s.mux.Handle("POST /api/tasks/{id}/cancel", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCancelTask)))
	s.mux.Handle("POST /api/tasks/{id}/migrate", s.requireBrowserAuth(s.byRef(ids.Task, s.handleMigrateTask)))
	s.mux.Handle("POST /api/tasks/{id}/requeue", s.requireBrowserAuth(s.byRef(ids.Task, s.handleRequeueTask)))
	s.mux.Handle("GET /api/tasks/{id}/attempts", s.requireBrowserAuth(s.byRef(ids.Task, s.handleListTaskAttempts)))
	s.mux.Handle("POST /api/tasks/{id}/close", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCloseTerminal)))
	s.mux.Handle("GET /api/tasks/{id}/transcript", s.requireBrowserAuth(s.byRef(ids.Task, s.handleObservedTranscript)))
	s.mux.Handle("GET /api/tasks/{id}/nodes/{node}", s.requireBrowserAuth(s.byRef(ids.Task, s.handleNodeDetail)))
	s.mux.Handle("GET /api/chats/{id}/nodes/{node}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatNodeDetail)))
	s.mux.Handle("GET /api/tasks/{id}/scrollback", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTerminalScrollback)))
	s.mux.Handle("GET /api/tasks/{id}/events", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskEvents)))
	s.mux.Handle("POST /api/tasks/{id}/control", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskControl)))
	s.mux.Handle("POST /api/chats/{id}/control", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatControl)))
	s.mux.Handle("GET /api/tasks/{id}/delivery", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskDeliveryPlan)))
	s.mux.Handle("GET /api/tasks/{id}/acceptance", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskAcceptance)))
	s.mux.Handle("PUT /api/tasks/{id}/expedite", s.requireBrowserAuth(s.byRef(ids.Task, s.handleExpedite("task"))))
	s.mux.Handle("PUT /api/chats/{id}/expedite", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleExpedite("chat"))))
	s.mux.Handle("PUT /api/tasks/{id}/keep", s.requireBrowserAuth(s.byRef(ids.Task, s.handleKeep("task"))))
	s.mux.Handle("PUT /api/chats/{id}/keep", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleKeep("chat"))))
	s.mux.Handle("GET /api/storage", s.requireBrowserAuth(s.handleGetStorage))
	s.mux.Handle("PUT /api/storage/retention", s.requireBrowserAuth(s.handlePutRetention))
	s.mux.Handle("GET /api/storage/compact", s.requireBrowserAuth(s.handleGetCompaction))
	s.mux.Handle("POST /api/storage/compact", s.requireBrowserAuth(s.handleCompactNow))
	s.mux.Handle("POST /api/tasks/{id}/shells/kill", s.requireBrowserAuth(s.byRef(ids.Task, s.handleShellAction("task", "kill"))))
	s.mux.Handle("POST /api/tasks/{id}/shells/ask", s.requireBrowserAuth(s.byRef(ids.Task, s.handleShellAction("task", "ask"))))
	s.mux.Handle("POST /api/chats/{id}/shells/kill", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleShellAction("chat", "kill"))))
	s.mux.Handle("POST /api/chats/{id}/shells/ask", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleShellAction("chat", "ask"))))
	// Shells left running by finished sessions (SYR-DCEZV): reminders, Keep running, policy.
	s.mux.Handle("POST /api/tasks/{id}/shells/keep", s.requireBrowserAuth(s.byRef(ids.Task, s.handleKeepShells("task"))))
	s.mux.Handle("POST /api/chats/{id}/shells/keep", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleKeepShells("chat"))))
	s.mux.Handle("GET /api/shells/reminders", s.requireBrowserAuth(s.handleListShellReminders))
	s.mux.Handle("GET /api/settings/shells", s.requireBrowserAuth(s.handleGetShellPolicy))
	s.mux.Handle("PUT /api/settings/shells", s.requireBrowserAuth(s.handlePutShellPolicy))
	s.mux.Handle("GET /api/settings/editor", s.requireBrowserAuth(http.HandlerFunc(s.handleGetEditorSettings)))
	s.mux.Handle("PUT /api/settings/editor", s.requireBrowserAuth(http.HandlerFunc(s.handlePutEditorSettings)))
	s.mux.Handle("PUT /api/workers/{id}/ssh-host", s.requireBrowserAuth(s.byRef(ids.Machine, s.handlePutWorkerSSHHost)))
	s.mux.Handle("POST /api/workers/{id}/ssh-test", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleTestWorkerSSH)))
	s.mux.Handle("GET /api/reviews", s.requireBrowserAuth(s.handleListReviews))
	s.mux.Handle("GET /api/review-decisions", s.requireBrowserAuth(s.handleReviewDecisions))
	s.mux.Handle("GET /api/audit", s.requireBrowserAuth(s.handleListAudit))
	// Transfer execution (SYR-M32P9): move repo state between machines, probe a pair.
	s.mux.Handle("POST /api/transfers", s.requireBrowserAuth(s.handleMoveFiles))
	s.mux.Handle("POST /api/transfers/probe", s.requireBrowserAuth(s.handleProbeTransfer))

	// Human control (PRD §5.8a): interventions, holds, open requests, the fleet timeline.
	s.mux.Handle("POST /api/tasks/{id}/suspend", s.requireBrowserAuth(s.byRef(ids.Task, s.handleSuspendTask)))
	s.mux.Handle("POST /api/tasks/{id}/resume", s.requireBrowserAuth(s.byRef(ids.Task, s.handleResumeTask)))
	s.mux.Handle("POST /api/tasks/{id}/veto", s.requireBrowserAuth(s.byRef(ids.Task, s.handleVetoTask)))
	s.mux.Handle("POST /api/tasks/{id}/adopt", s.requireBrowserAuth(s.byRef(ids.Task, s.handleAdoptObservedTask)))
	s.mux.Handle("DELETE /api/tasks/{id}/adopt", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCancelPendingAdopt)))
	s.mux.Handle("GET /api/observed/adopts", s.requireBrowserAuth(s.handleListPendingAdopts))
	s.mux.Handle("POST /api/chats/{id}/suspend", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSuspendChat)))
	s.mux.Handle("POST /api/chats/{id}/resume", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleResumeChat)))
	s.mux.Handle("POST /api/chats/{id}/stop", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleStopChat)))
	s.mux.Handle("POST /api/chats/{id}/switch-machine", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleSwitchChatMachine)))
	s.mux.Handle("POST /api/chats/{id}/veto", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleVetoChat)))
	s.mux.Handle("POST /api/chats/{id}/release", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleReleaseChat)))
	s.mux.Handle("GET /api/chats/{id}/release-hint", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatReleaseHint)))
	s.mux.Handle("POST /api/chats/{id}/readopt", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleReadoptChat)))
	s.mux.Handle("POST /api/workers/{id}/agents/{agent}/install", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleInstallAgent)))
	s.mux.Handle("POST /api/workers/{id}/drain", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleDrainWorker)))
	s.mux.Handle("POST /api/workers/{id}/suspend-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.workerControl((*Hub).SuspendAll))))
	s.mux.Handle("POST /api/workers/{id}/resume-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.workerControl((*Hub).ResumeAll))))
	s.mux.Handle("POST /api/workers/{id}/stop-all", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleStopAllWorker)))
	s.mux.Handle("POST /api/projects/{id}/stop", s.requireBrowserAuth(s.byRef(ids.Project, s.handleStopProject)))
	s.mux.Handle("GET /api/fleet/pause", s.requireBrowserAuth(s.handleGetFleetPause))
	s.mux.Handle("POST /api/fleet/pause", s.requireBrowserAuth(s.handlePauseFleet))
	s.mux.Handle("POST /api/fleet/stop", s.requireBrowserAuth(s.handleStopFleet))
	s.mux.Handle("POST /api/fleet/resume", s.requireBrowserAuth(s.handleResumeFleet))
	s.mux.Handle("GET /api/holds", s.requireBrowserAuth(s.handleListHolds))
	s.mux.Handle("POST /api/holds", s.requireBrowserAuth(s.handleCreateHold))
	s.mux.Handle("POST /api/holds/{id}/release", s.requireBrowserAuth(s.byRef(ids.Hold, s.handleReleaseHold)))
	s.mux.Handle("GET /api/requests", s.requireBrowserAuth(s.handleListRequests))
	s.mux.Handle("POST /api/requests/{id}/resolve", s.requireBrowserAuth(s.byRef(ids.Request, s.handleResolveRequest)))
	s.mux.Handle("GET /api/directives", s.requireBrowserAuth(s.handleListDirectives))
	s.mux.Handle("POST /api/directives", s.requireBrowserAuth(s.handleCreateDirective))
	s.mux.Handle("POST /api/directives/{id}/end", s.requireBrowserAuth(s.byRef(ids.Directive, s.handleEndDirective)))
	s.mux.Handle("POST /api/policy", s.requireBrowserAuth(s.handleSetPolicy))
	s.mux.Handle("GET /api/policy-proposals", s.requireBrowserAuth(s.handleListPolicyProposals))
	s.mux.Handle("POST /api/policy-proposals/{id}/approve", s.requireBrowserAuth(s.byRef(ids.Policy, s.handleApprovePolicyProposal)))
	s.mux.Handle("POST /api/policy-proposals/{id}/deny", s.requireBrowserAuth(s.byRef(ids.Policy, s.handleDenyPolicyProposal)))
	s.mux.Handle("GET /api/overrides", s.requireBrowserAuth(s.handleListOverrides))
	s.mux.Handle("POST /api/overrides", s.requireBrowserAuth(s.handleCreateOverride))
	s.mux.Handle("POST /api/overrides/{id}/approve", s.requireBrowserAuth(s.byRef(ids.Override, s.decideOverrideHandler(true))))
	s.mux.Handle("POST /api/overrides/{id}/deny", s.requireBrowserAuth(s.byRef(ids.Override, s.decideOverrideHandler(false))))
	s.mux.Handle("GET /api/vetoes", s.requireBrowserAuth(s.handleListVetoes))
	s.mux.Handle("POST /api/vetoes/{id}/dismiss", s.requireBrowserAuth(s.byRef(ids.Veto, s.handleDismissVeto)))
	s.mux.Handle("GET /api/events", s.requireBrowserAuth(s.handleListFleetEvents))
	s.mux.Handle("GET /api/events/recent", s.requireBrowserAuth(s.handleRecentEvents))
	// Questions (PRD §5.8b): the fleet-wide queue, side conversations, delegation.
	s.registerQuestionRoutes()

	// Chats: agent chats (subscription-backed; see hub_agentchat.go) and orchestrator chats.
	s.mux.Handle("GET /api/chats", s.requireBrowserAuth(s.handleListChatSessions))
	s.mux.Handle("POST /api/chats", s.requireBrowserAuth(s.handleCreateChatSession))
	s.mux.Handle("POST /api/chats/orchestrator", s.requireBrowserAuth(s.handleEnsureOrchestratorChat))
	s.mux.Handle("GET /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleGetChat)))
	s.mux.Handle("PATCH /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleRenameChatSession)))
	s.mux.Handle("DELETE /api/chats/{id}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleDeleteChatSession)))
	s.mux.Handle("GET /api/chats/{id}/events", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatEvents)))
	s.mux.Handle("GET /api/chats/{id}/messages", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleListChatMessages)))
	// File viewer: repo roots, tool call detail, current files (file_viewer.go).
	s.registerFileViewerRoutes()
	// Session save: chat Markdown, terminal text, saved-session viewer (session_save.go).
	s.registerSessionSaveRoutes()
	s.mux.Handle("GET /api/agents/accounts", s.requireBrowserAuth(s.handleListAgentAccounts))
	s.mux.Handle("POST /api/agents/accounts/refresh", s.requireBrowserAuth(s.handleRefreshAgentAccounts))
	s.mux.Handle("PUT /api/agents/accounts/xai-management-key", s.requireBrowserAuth(s.handlePutXAIManagementKey))
	s.mux.Handle("DELETE /api/agents/accounts/xai-management-key", s.requireBrowserAuth(s.handleDeleteXAIManagementKey))
	s.mux.Handle("POST /api/attachments", s.requireBrowserAuth(s.handleUploadAttachment))

	// WebSocket endpoints
	s.mux.HandleFunc("GET /ws/worker", s.handleWorkerWS)
	s.mux.HandleFunc("GET /ws/client", s.handleClientWS)

	// Streamable HTTP / SSE MCP endpoint
	if s.cfg.EnableMCPHTTP {
		// One MCP server for every authenticated caller (recovery key, any device
		// credential, --no-auth): all of them get the same tools. MCP-kind device
		// credentials differ only in being refused everywhere but /mcp and /mcp/issues.
		mcpSrv := NewMCPServer(serverControlPlane{FleetService: s.service}, s.version, s.orch)
		s.mcpServers = append(s.mcpServers, mcpSrv)
		mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil)
		s.mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := s.auth.AuthenticateMCP(r)
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			r = r.WithContext(withAuditActor(withIdentity(r.Context(), id), id.User, auditSourceMCP))
			mcpHandler.ServeHTTP(w, r)
		}))

		// Universal issue-bus + ephemeral signal MCP endpoint for external and standalone agents.
		issueMCPHandler, issueMCPSrv := s.hub.IssueMCPHTTPHandler(s.version, IssueMCPOptions{IncludeSignals: true})
		s.mcpServers = append(s.mcpServers, issueMCPSrv)
		s.mux.Handle("/mcp/issues", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := s.auth.AuthenticateMCP(r)
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			r = r.WithContext(withAuditActor(withIdentity(r.Context(), id), id.User, auditSourceMCP))
			issueMCPHandler.ServeHTTP(w, r)
		}))
	}

	// Embedded Solid PWA static assets & SPA fallback
	s.mux.Handle("/", SPAHandler())
}

func (s *Server) requireBrowserAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.auth.Authenticate(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		// MCP credentials are for /mcp only: they never reach the REST API or sockets.
		if id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "MCP credentials only work on /mcp"})
			return
		}
		// Control actions are audited against the authenticated identity.
		r = r.WithContext(withAuditActor(withIdentity(r.Context(), id), id.User, restAuditSource(r)))
		s.withQueryRefs(next).ServeHTTP(w, r)
	})
}

// hubInstance is new each time the hub process starts: the desktop app reloads its page
// when it reconnects to another instance (a restart, an upgrade).
var hubInstance = func() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}()

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  s.version,
		"instance": hubInstance,
		"time":     time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	id, ok := s.auth.Authenticate(r)
	if ok && id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
		id, ok = auth.Identity{}, false
	}
	s.cfgMu.RLock()
	prov := s.cfg.Orchestrator.Provider
	model := effectiveModel(s.cfg.Orchestrator)
	s.cfgMu.RUnlock()
	resp := map[string]any{
		"authenticated": ok,
		"auth_required": s.auth.AuthRequired(),
		"user":          id.User,
		"display_name":  s.hub.displayName(r.Context(), id.User),
		"method":        id.Method,
		"provider":      prov,
		"model":         model,
	}
	if id.Device != nil {
		resp["device"] = s.viewDevice(*id.Device, id.Device.ID)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetFleet(w http.ResponseWriter, r *http.Request) {
	res, err := s.service.FleetStatus(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	tasks, _ := s.store.ListTasks(r.Context(), "", "", 100)
	projects, _ := s.store.ListProjects(r.Context())
	repos, _ := s.store.ListRepos(r.Context(), "")
	usage, _ := s.store.GetUsageSummary(r.Context())
	reviews, _ := s.store.ListReviews(r.Context())
	if tasks == nil {
		tasks = []store.Task{}
	}
	if projects == nil {
		projects = []store.Project{}
	}
	if repos == nil {
		repos = []store.Repo{}
	}
	if reviews == nil {
		reviews = []store.Review{}
	}
	directives, _ := s.store.ListDirectives(r.Context(), store.DirectiveFilter{ActiveOnly: true, Now: s.hub.directiveClock(), Limit: 500})
	if directives == nil {
		directives = []store.Directive{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workers":            res.Workers,
		"active_tasks_count": res.ActiveTasksCount,
		"tasks":              tasks,
		"projects":           projects,
		"repos":              s.repoViews(r, repos, false),
		"usage":              usage,
		"controller_version": s.version,
		"pause":              res.Pause,
		"autopilot":          s.hub.AutopilotState(r.Context()),
		"activity":           s.hub.activityList(),
		"stalls":             s.hub.stallList(r.Context()),
		"reviews":            reviews,
		"directives":         directives,
		"machine_groups":     s.hub.machineGroups(r.Context()),
	})
}

func (s *Server) handleSetWorkerDefaultShell(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		DefaultShell string `json:"default_shell"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	shell := strings.TrimSpace(body.DefaultShell)
	if shell != "" && !protocol.ValidTerminalShellID(shell) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown terminal shell: " + shell})
		return
	}
	if err := s.store.SetWorkerDefaultShell(r.Context(), id, shell); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	wk, err := s.store.GetWorker(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	view := toWorkerView(wk, s.hub.slotUse(r.Context())[wk.ID], s.hub.WorkerMetrics(wk.ID))
	if view.Status == store.WorkerOnline && !s.hub.IsWorkerConnected(wk.ID) {
		view.Status = store.WorkerOffline
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindWorker, view)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "default_shell": shell, "worker": view})
}

func (s *Server) handleSetWorkerAgentsUseGitBash(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		AgentsUseGitBash bool `json:"agents_use_git_bash"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := s.store.SetWorkerAgentsUseGitBash(r.Context(), id, body.AgentsUseGitBash); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	wk, err := s.store.GetWorker(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	view := toWorkerView(wk, s.hub.slotUse(r.Context())[wk.ID], s.hub.WorkerMetrics(wk.ID))
	if view.Status == store.WorkerOnline && !s.hub.IsWorkerConnected(wk.ID) {
		view.Status = store.WorkerOffline
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindWorker, view)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agents_use_git_bash": body.AgentsUseGitBash, "worker": view})
}

func (s *Server) handleDeleteWorker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var name, sid string
	wk, getErr := s.store.GetWorker(r.Context(), id)
	if getErr == nil {
		name, sid = wk.Name, wk.SID
	}
	connected := s.hub.IsWorkerConnected(id)
	var creds []removedCred
	if getErr == nil && wk.Launch == store.LaunchManual {
		creds = s.removedCreds(r.Context(), id)
	}
	// The close code (4001) makes a connected syred uninstall itself and stop; the
	// attach loop ends with the record. The hub uninstalls it as well (below).
	s.hub.DisconnectWorker(id)
	s.attach.stop(id)
	// Its transfer key and grants are revoked and the other daemons drop its peer lines.
	if getErr == nil {
		s.hub.revokeMachineTransfer(r.Context(), id, sid)
	}
	// The chats on it can take no turn there any more: the user's sessions on issues
	// end (failed), before the tasks lose their machine.
	if getErr == nil {
		s.hub.endDirectChatSessionsOn(r.Context(), id)
	}
	if err := s.store.DeleteWorker(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindWorkerDeleted, id)
	msg := "Removed worker"
	if name != "" {
		msg += " " + name
	}
	s.hub.recordAudit(r.Context(), store.AuditEvent{
		Action:    AuditWorkerRemove,
		WorkerID:  id,
		WorkerSID: sid,
		Message:   msg,
		MetaJSON:  auditMeta(map[string]any{"name": name}),
	})
	if getErr == nil {
		if wk.Launch == store.LaunchGuest {
			go s.removeGuestProxy(context.WithoutCancel(r.Context()), wk)
		} else {
			s.uninstallRemovedMachine(r.Context(), wk, connected, creds)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleFSList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	workerID := strings.TrimSpace(q.Get("worker_id"))
	if workerID == "" {
		// Pick first online worker if not explicitly specified
		workers, _ := s.store.ListWorkers(r.Context())
		for _, wk := range workers {
			if wk.Status == store.WorkerOnline && s.hub.IsWorkerConnected(wk.ID) {
				workerID = wk.ID
				break
			}
		}
	}
	if workerID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no online worker selected"})
		return
	}
	dirsOnly := q.Get("dirs_only") != "false"
	rpcCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgFSList, protocol.FSListRequest{
		Path:     q.Get("path"),
		Prefix:   q.Get("prefix"),
		DirsOnly: dirsOnly,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.FSListResult](env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSSHHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := sshutil.DiscoverHosts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	workers, _ := s.store.ListWorkers(r.Context())
	type hostView struct {
		sshutil.SSHHost
		Added bool `json:"added"`
	}
	out := make([]hostView, 0, len(hosts))
	for _, h := range hosts {
		added := false
		for _, wk := range workers {
			if workerMatchesSSHHost(wk, h) {
				added = true
				break
			}
		}
		out = append(out, hostView{SSHHost: h, Added: added})
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": out})
}

// workerMatchesSSHHost reports whether a machine is the ~/.ssh/config host h. A machine
// the hub installed over SSH matches exactly its target; one started by hand matches by
// name, host group or HostName (several aliases can share a HostName, e.g. containers or
// WSL on other ports, so the SSH target is preferred whenever it is known).
func workerMatchesSSHHost(wk store.Worker, h sshutil.SSHHost) bool {
	if wk.SSHTarget != "" {
		return strings.EqualFold(wk.SSHTarget, h.Alias)
	}
	return strings.EqualFold(wk.Name, h.Alias) ||
		strings.EqualFold(wk.HostGroup, h.Alias) ||
		(h.HostName != "" && strings.EqualFold(wk.Name, h.HostName))
}

func (s *Server) handleSSHBootstrap(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target     string `json:"target"`
		Sandbox    bool   `json:"sandbox"`
		EnableMock bool   `json:"enable_mock"`
		// AcceptHostKey is the SHA256 host key fingerprint the operator confirmed after
		// a previous attempt returned host_key_confirmation_required.
		AcceptHostKey string `json:"accept_host_key"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if _, err := sshutil.ParseTarget(body.Target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// The hub attaches over SSH with its own key, which bootstrap allows (restricted to
	// `syred attach`): no machine credential.
	grant, err := s.hubKeyGrant(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	opts := sshutil.BootstrapOptions{
		Target:        body.Target,
		HubKey:        grant,
		Sandbox:       body.Sandbox,
		EnableMock:    body.EnableMock,
		AcceptHostKey: body.AcceptHostKey,
		HubVersion:    s.version,
		CacheDir:      s.releaseCacheDir(),
		Logger:        s.logger,
	}

	// Progress is always streamed as server-sent events: `stage` frames, then one
	// terminal `done` frame carrying the result.
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.logger.Error("ssh bootstrap: response writer cannot stream")
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	opts.OnStage = func(stage, label, detail string) {
		b, _ := json.Marshal(map[string]any{"type": "stage", "stage": stage, "label": label, "detail": detail}, protocol.JSONOptions)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		flusher.Flush()
	}
	res := s.launch.bootstrap(r.Context(), opts)
	s.afterSSHBootstrap(r.Context(), res)
	b, _ := json.Marshal(map[string]any{"type": "done", "result": res}, protocol.JSONOptions)
	_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
	flusher.Flush()
}

func (s *Server) handleGetUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := s.store.GetUsageSummary(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, usage)
}

// agentUseDays is the period the footer orders agents by (SYR-EJN4F).
const agentUseDays = 14

// handleAgentUse serves GET /api/usage/agents: how often each agent ran through Syre in
// the last 14 days (sessions started plus agent-chat turns), across the fleet. The UI
// orders agents by it.
func (s *Server) handleAgentUse(w http.ResponseWriter, r *http.Request) {
	since := time.Now().UTC().Add(-agentUseDays * 24 * time.Hour)
	counts, err := s.store.AgentUse(r.Context(), since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": agentUseDays, "since": since.Format(time.RFC3339), "counts": counts})
}

func applySavedOrchestratorSettings(orch *config.OrchestratorConfig, saved map[string]string, box *secrets.Box, logger *slog.Logger) {
	if v := strings.TrimSpace(saved["llm_provider"]); v != "" {
		orch.Provider = v
	}
	if v := strings.TrimSpace(saved["llm_model"]); v != "" {
		orch.Model = v
	}
	if v, ok := saved["llm_base_url"]; ok {
		orch.BaseURL = strings.TrimSpace(v)
	}
	if v := strings.TrimSpace(saved[llmAPIKeySetting]); v != "" {
		key, err := box.Open(secrets.Setting(llmAPIKeySetting), v)
		if err != nil {
			logger.Error("cannot decrypt the saved LLM API key; re-enter it in Settings or restore the secret key file", "err", err)
		} else {
			orch.APIKey = key
		}
	}
}

type settingsResponse struct {
	LLMProvider           string `json:"llm_provider"`
	LLMModel              string `json:"llm_model"`
	LLMBaseURL            string `json:"llm_base_url"`
	LLMAPIKeySet          bool   `json:"llm_api_key_set"`
	DefaultAgent          string `json:"default_agent"`
	DefaultModel          string `json:"default_model"`
	LastUsedMachine       string `json:"last_used_machine"`
	LastUsedAgent         string `json:"last_used_agent"`
	LastUsedModel         string `json:"last_used_model"`
	DefaultPermissionMode string `json:"default_permission_mode"`
	TerminalFontSize      int    `json:"terminal_font_size"`
	ChatFontSize          int    `json:"chat_font_size"`
	NotifySound           bool   `json:"notify_sound"`
	NotifyDesktop         bool   `json:"notify_desktop"`
	// VetoAckMinutes is how long a veto waits for the agent's acknowledgement before it
	// escalates in Needs you.
	VetoAckMinutes int `json:"veto_ack_minutes"`
	// DeviceIdleDays is how long a signed-in device may go unused before it must pair
	// again (sliding expiry).
	DeviceIdleDays int `json:"device_idle_days"`
	// Global delivery defaults (SYR-H50YW).
	DefaultDeliveryMode string `json:"default_delivery_mode"`
	DefaultMergeStyle   string `json:"default_merge_style"`
	// IssueLeaseTTLSeconds is how long an issue lease lasts without a heartbeat (default 600 = 10m).
	IssueLeaseTTLSeconds int `json:"issue_lease_ttl_seconds"`
	// VerifyTimeoutSeconds is the timeout for issue verification commands in seconds (default 1200 = 20m).
	VerifyTimeoutSeconds int `json:"verify_timeout_seconds"`
	// PulseDebounceSeconds is the board pulse batching window in seconds (default 20s).
	PulseDebounceSeconds int `json:"pulse_debounce_seconds"`
	// AutopilotGlobal enables Autopilot Play across all projects unless explicitly paused.
	AutopilotGlobal bool `json:"autopilot_global"`
	// DispatchUnit is the fleet default scheduling granularity ("initiative" | "epic" | "issue"; SYR-RMP1P).
	DispatchUnit string `json:"dispatch_unit"`
	// EpicAffinity prefers keeping sibling issues of an epic on the same machine (SYR-RMP1P).
	EpicAffinity bool `json:"epic_affinity"`
	// RoutingPolicy is the fleet default per-stage model/subscription routing policy (SYR-7PHCM).
	RoutingPolicy *store.RoutingPolicy `json:"routing_policy,omitzero"`
	// RecoveryPolicy is the fleet default per-category failure recovery policy (SYR-8D5WZ).
	RecoveryPolicy *store.RecoveryPolicy `json:"recovery_policy,omitzero"`
	// Stall is the stall handling ladder (docs/design/stall-handling.md).
	Stall StallSettings `json:"stall"`
	// OrchestratorWorkerID is the machine new Orchestrator chats run on ("" = the hub's own).
	OrchestratorWorkerID string `json:"orchestrator_worker_id"`
	// RetryLimit is how many times an issue run failing for a retryable reason runs again.
	RetryLimit int `json:"retry_limit"`
	// WorkspaceFolder is the fleet workspace folder as stored ("" until the user picks one).
	WorkspaceFolder string `json:"workspace_folder"`
	// BranchTemplate is the fleet's branch-name template ("" = Syre's default; SYR-3XZER).
	BranchTemplate string `json:"branch_template"`
	// BranchUser is what {user} means in a branch template: the OS user running the hub,
	// the same for Autopilot's branches and the UI's suggestions.
	BranchUser string `json:"branch_user"`
	// OrchestratorPolicyWrites is tighten (default), confirm, or none.
	OrchestratorPolicyWrites string `json:"orchestrator_policy_writes"`
	// OverrideSelfApprove lets the orchestrator approve its own override requests (default
	// off: every override waits for the user).
	OverrideSelfApprove bool `json:"override_self_approve"`
	// OrchestratorBackend is "agent": the orchestrator is an agent chat on a
	// logged-in agent CLI. The API-key fields above configure only the optional
	// "api" backend, so APIKeyRequired is always false.
	OrchestratorBackend string `json:"orchestrator_backend"`
	APIKeyRequired      bool   `json:"api_key_required"`
	OrchestratorChatID  string `json:"orchestrator_chat_id,omitempty"`
}

func (s *Server) buildSettingsResponse(ctx context.Context) settingsResponse {
	saved, _ := s.store.GetAllSettings(ctx)
	s.cfgMu.RLock()
	orch := s.cfg.Orchestrator
	s.cfgMu.RUnlock()

	perm := saved["default_permission_mode"]
	if perm == "" {
		perm = protocol.PermissionFullAccess
	}
	fontSize, _ := strconv.Atoi(saved["terminal_font_size"])
	if fontSize < 10 || fontSize > 24 {
		fontSize = 13
	}
	chatFontSize, _ := strconv.Atoi(saved["chat_font_size"])
	if chatFontSize < 11 || chatFontSize > 24 {
		chatFontSize = 14
	}
	notifySound := saved["notify_sound"] != "false"
	notifyDesktop := saved["notify_desktop"] == "true"

	return settingsResponse{
		LLMProvider:              orch.Provider,
		LLMModel:                 effectiveModel(orch),
		LLMBaseURL:               orch.BaseURL,
		LLMAPIKeySet:             orch.APIKey != "",
		DefaultAgent:             saved["default_agent"],
		DefaultModel:             saved["default_model"],
		OrchestratorWorkerID:     saved[orchestratorWorkerSetting],
		WorkspaceFolder:          saved[workspaceFolderSetting],
		BranchTemplate:           saved[branchTemplateSetting],
		BranchUser:               hubUser(),
		RetryLimit:               s.hub.retryLimit(ctx),
		LastUsedMachine:          saved["last_used_machine"],
		LastUsedAgent:            saved["last_used_agent"],
		LastUsedModel:            saved["last_used_model"],
		DefaultPermissionMode:    perm,
		TerminalFontSize:         fontSize,
		ChatFontSize:             chatFontSize,
		NotifySound:              notifySound,
		NotifyDesktop:            notifyDesktop,
		VetoAckMinutes:           int(s.hub.vetoAckTimeout(ctx).Minutes()),
		DeviceIdleDays:           deviceIdleDays(saved),
		DefaultDeliveryMode:      saved[deliveryModeSetting],
		DefaultMergeStyle:        firstNonEmpty(saved[mergeStyleSetting], store.MergeStyleSquash),
		IssueLeaseTTLSeconds:     int(s.hub.issueLeaseTTL(ctx).Seconds()),
		VerifyTimeoutSeconds:     int(s.hub.verifyTimeout(ctx).Seconds()),
		PulseDebounceSeconds:     int(s.hub.pulseDebounce(ctx).Seconds()),
		AutopilotGlobal:          s.hub.autopilotGlobal(ctx),
		DispatchUnit:             fleetDispatchUnitFromMap(saved),
		EpicAffinity:             fleetEpicAffinityFromMap(saved),
		RoutingPolicy:            fleetRoutingPolicyFromMap(saved),
		RecoveryPolicy:           mergeRecoveryPolicies(fleetRecoveryPolicyFromMap(saved), nil),
		Stall:                    stallSettingsFrom(saved),
		OrchestratorPolicyWrites: s.hub.orchestratorPolicyWrites(ctx),
		OverrideSelfApprove:      s.hub.overrideSelfApprove(ctx),
		OrchestratorBackend:      store.ChatBackendAgent,
		OrchestratorChatID:       saved[orchestratorChatSetting],
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildSettingsResponse(r.Context()))
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body SettingsUpdate
	if !decodeJSON(w, r, &body) {
		return
	}
	// MCP-kind credentials never get here (requireBrowserAuth refuses them).
	if err := s.applySettings(r.Context(), body); err != nil {
		writeSettingsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.buildSettingsResponse(r.Context()))
}

func (s *Server) resolveGitTarget(ctx context.Context, workerID, workdir, taskID string) (string, string, error) {
	workerID = resolveRef(ctx, s.store, ids.Machine, workerID)
	taskID = resolveRef(ctx, s.store, ids.Task, taskID)
	if taskID != "" {
		t, err := s.store.GetTask(ctx, taskID)
		if err != nil {
			return "", "", err
		}
		if workerID == "" {
			workerID = t.WorkerID
		}
		if workdir == "" {
			if t.EffectiveDir != "" {
				workdir = t.EffectiveDir
			} else {
				workdir = t.Workdir
			}
		}
	}
	if workerID == "" || workdir == "" {
		return "", "", errors.New("worker_id and workdir (or task_id) are required")
	}
	return workerID, workdir, nil
}

func (s *Server) handleGitInspect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	workerID, workdir, err := s.resolveGitTarget(r.Context(), q.Get("worker_id"), q.Get("workdir"), q.Get("task_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rpcCtx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgGitInspect, protocol.GitInspectRequest{Workdir: workdir})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitInspectResult](env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGitCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID string `json:"worker_id"`
		Workdir  string `json:"workdir"`
		TaskID   string `json:"task_id"`
		Message  string `json:"message"`
		StageAll *bool  `json:"stage_all"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.TaskID = resolveRef(r.Context(), s.store, ids.Task, body.TaskID)
	workerID, workdir, err := s.resolveGitTarget(r.Context(), body.WorkerID, body.Workdir, body.TaskID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	stageAll := true
	if body.StageAll != nil {
		stageAll = *body.StageAll
	}
	rpcCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgGitCommit, protocol.GitCommitRequest{
		Workdir:  workdir,
		Message:  body.Message,
		StageAll: stageAll,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitCommitResult](env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if res.OK && body.TaskID != "" {
		ev := store.TaskEvent{
			TaskID:    body.TaskID,
			Kind:      "control",
			Message:   "Git commit " + res.CommitSHA + ": " + strings.TrimSpace(body.Message),
			CreatedAt: time.Now().UTC(),
		}
		if id, err := s.store.AppendEvent(r.Context(), ev); err == nil {
			ev.ID = id
		}
		s.hub.broadcastFleetUpdate(protocol.FleetKindEvent, ev)
	}
	if res.OK {
		s.hub.recordAudit(r.Context(), store.AuditEvent{
			Action:   AuditGitCommit,
			WorkerID: workerID,
			TaskID:   body.TaskID,
			Message:  "Git commit " + res.CommitSHA + ": " + firstLine(body.Message),
			MetaJSON: auditMeta(map[string]any{"sha": res.CommitSHA, "workdir": workdir}),
		})
	}
	writeJSON(w, http.StatusOK, res)
}

// firstLine returns the trimmed first line of s, capped at 200 bytes.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "…"
	}
	return s
}

func (s *Server) handleGitCheckoutCleanup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID string `json:"worker_id"`
		Workdir  string `json:"workdir"`
		TaskID   string `json:"task_id"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	workerID, workdir, err := s.resolveGitTarget(r.Context(), body.WorkerID, body.Workdir, body.TaskID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rpcCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{Workdir: workdir})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitCheckoutCleanupResult](env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	items, err := s.service.ListTasks(r.Context(), q.Get("status"), q.Get("worker_id"), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": items})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req SessionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, tk, err := s.service.DispatchSession(r.Context(), req)
	if err != nil {
		// The new task's issue was created but the session didn't start: say which
		// issue, so the dialog retries on it instead of creating another.
		if nde := (*NewTaskDispatchError)(nil); errors.As(err, &nde) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "issue_id": tk.ID, "issue_sid": tk.SID})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wait := strings.EqualFold(r.URL.Query().Get("wait"), "true") || r.URL.Query().Get("wait") == "1"
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeout"))

	res, err := s.service.GetTaskResult(r.Context(), id, wait, timeout)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSteerTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		InputText     string `json:"input_text"`
		AppendNewline *bool  `json:"append_newline"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	appendNL := true
	if body.AppendNewline != nil {
		appendNL = *body.AppendNewline
	}
	res, err := s.service.SteerTask(r.Context(), id, body.InputText, appendNL)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		GraceS int `json:"grace_s"`
	}
	if requestHasBody(r) && !decodeJSON(w, r, &body) {
		return
	}
	res, err := s.service.CancelTaskWithGrace(r.Context(), id, body.GraceS)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTaskEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	afterID, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.store.ListEvents(r.Context(), id, afterID, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if events == nil {
		events = []store.TaskEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleListChatSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListChatSessions(r.Context(), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sessions == nil {
		sessions = []store.ChatSession{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleListChatMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	msgs, err := s.store.ListChatMessages(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if msgs == nil {
		msgs = []store.ChatMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	var (
		workerID   string
		sessionID  string
		filename   string
		dataBase64 string
		rawBytes   []byte
	)

	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(worker.MaxAttachmentBytes + 1024*1024); err != nil {
			if isBodyTooLarge(err) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart upload: " + err.Error()})
			return
		}
		workerID = strings.TrimSpace(r.FormValue("worker_id"))
		sessionID = strings.TrimSpace(r.FormValue("session_id"))
		file, hdr, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field"})
			return
		}
		defer file.Close()
		limited := io.LimitReader(file, worker.MaxAttachmentBytes+1)
		rawBytes, err = io.ReadAll(limited)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(rawBytes) > worker.MaxAttachmentBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 12 MiB limit"})
			return
		}
		filename = hdr.Filename
		dataBase64 = base64.StdEncoding.EncodeToString(rawBytes)
	} else {
		var body struct {
			WorkerID   string `json:"worker_id"`
			SessionID  string `json:"session_id"`
			Filename   string `json:"filename"`
			DataBase64 string `json:"data_base64"`
		}
		if !decodeJSON(w, r, &body) {
			return
		}
		workerID = strings.TrimSpace(body.WorkerID)
		sessionID = strings.TrimSpace(body.SessionID)
		filename = strings.TrimSpace(body.Filename)
		dataBase64 = strings.TrimSpace(body.DataBase64)
		var err error
		rawBytes, err = base64.StdEncoding.DecodeString(dataBase64)
		if err != nil || len(rawBytes) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or empty base64 file data"})
			return
		}
		if len(rawBytes) > worker.MaxAttachmentBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 12 MiB limit"})
			return
		}
	}

	// Resolve target worker (explicit -> localhost -> first online worker).
	if workerID == "" {
		workers, _ := s.store.ListWorkers(r.Context())
		for _, wk := range workers {
			if wk.Status == store.WorkerOnline && s.hub.IsWorkerConnected(wk.ID) &&
				(strings.EqualFold(wk.Name, "localhost") || strings.EqualFold(wk.HostGroup, "localhost") || wk.Tags["local"] == "true") {
				workerID = wk.ID
				break
			}
		}
		if workerID == "" {
			for _, wk := range workers {
				if wk.Status == store.WorkerOnline && s.hub.IsWorkerConnected(wk.ID) {
					workerID = wk.ID
					break
				}
			}
		}
	}

	if workerID != "" && s.hub.IsWorkerConnected(workerID) {
		rpcCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgFileUpload, protocol.FileUploadRequest{
			SessionID:  sessionID,
			Filename:   filename,
			DataBase64: dataBase64,
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		res, err := protocol.DecodePayload[protocol.FileUploadResult](env)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !res.OK {
			writeJSON(w, http.StatusBadRequest, res)
			return
		}
		out := map[string]any{
			"ok":          true,
			"worker_id":   workerID,
			"remote_path": res.RemotePath,
			"filename":    res.Filename,
			"size":        res.Size,
		}
		if mt, ok := s.hub.stagedImages.Stage(res.RemotePath, res.Filename, rawBytes); ok {
			out["is_image"] = true
			out["media_type"] = mt
		}
		writeJSON(w, http.StatusCreated, out)
		return
	}

	// Local controller fallback when no worker daemon is currently connected.
	savedPath, err := worker.SaveScratchAttachment("", sessionID, filename, rawBytes)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	safeName := worker.SanitizeAttachmentFilename(filename)
	out := map[string]any{
		"ok":          true,
		"worker_id":   "controller-local",
		"remote_path": savedPath,
		"filename":    safeName,
		"size":        int64(len(rawBytes)),
	}
	if mt, ok := s.hub.stagedImages.Stage(savedPath, safeName, rawBytes); ok {
		out["is_image"] = true
		out["media_type"] = mt
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleWorkerWS(w http.ResponseWriter, r *http.Request) {
	// syred never sends an Origin; a browser always does on a websocket. Without this a
	// web page could register as a machine under --no-auth and receive task prompts and
	// credential leases.
	if r.Header.Get("Origin") != "" {
		s.logger.Warn("rejected browser /ws/worker upgrade", "origin", r.Header.Get("Origin"), "host", r.Host)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "machines connect without an Origin"})
		return
	}
	bound, ok := s.authenticateMachine(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid machine credential"})
		return
	}
	conn, raw, err := acceptWebSocket(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		// An outbound syred asks for deflate (protocol.LinkCompresses).
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		s.logger.Warn("accept worker ws failed", "err", err)
		return
	}
	if bound.removed != nil {
		// A manual machine removed while offline: 4001 makes it uninstall itself.
		rec := *bound.removed
		s.forgetRemoval(r.Context(), rec.WorkerID)
		s.auditUninstall(withAuditActor(r.Context(), "system", ""), rec, true,
			"syred on "+machineLabel(rec)+" reconnected after its removal and was told to uninstall itself (close code 4001)", "")
		_ = conn.Close(websocket.StatusCode(protocol.WSCloseWorkerRemoved), "worker removed from fleet")
		return
	}
	ctx := withWorkerHubBase(withWorkerLoopback(r.Context(), auth.IsLoopbackRemote(r) && !auth.Proxied(r)), dialedBase(r))
	if bound.workerID != "" {
		ctx = withBoundMachine(ctx, bound)
	}
	s.hub.ServeWorkerConn(ctx, conn, raw)
}

func (s *Server) handleClientWS(w http.ResponseWriter, r *http.Request) {
	id, ok := s.auth.Authenticate(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	if id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "MCP credentials only work on /mcp"})
		return
	}
	// Browser sockets carry ambient cookie credentials, so the Origin must be this
	// controller (request Host) or an explicitly configured origin. Non-browser
	// clients that send no Origin are unaffected.
	if allowed, _ := checkOrigin(r, s.originPatterns); !allowed {
		s.logger.Warn("rejected cross-origin /ws/client upgrade", "origin", r.Header.Get("Origin"), "host", r.Host)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin websocket rejected"})
		return
	}
	conn, raw, err := acceptWebSocket(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.originPatterns,
		// Browsers offer permessage-deflate; take it, but compress each message on its own
		// (SYR-3PQ3G). This socket mixes text an attacker can influence (repo content,
		// terminal output) with what the user typed, so no compression context spans
		// messages: a BREACH-style size probe can't build on earlier messages. Secrets
		// (device tokens, the recovery key) never travel over it.
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		s.logger.Warn("accept client ws failed", "err", err)
		return
	}
	s.hub.ServeBrowserConn(withIdentity(r.Context(), id), conn, raw, id.User)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Invalid UTF-8 (file names, command output) is replaced with U+FFFD rather than
	// failing the response.
	_ = json.MarshalWrite(w, v, protocol.JSONOptions)
}
