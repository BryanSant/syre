package controller

import (
	"bytes"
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

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/clienterror"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/firewall"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/githost/githostssh"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/machineauth"
	"github.com/BryanSant/syre/internal/openeditor"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/signals"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/stall"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/transferkey"
	"github.com/BryanSant/syre/internal/worker"
)

// Server wires together HTTP REST API, Browser WS, Worker WS, MCP HTTP, and Embedded PWA.
// As on the Hub, a cluster's state is a part struct declared in its own file.
type Server struct {
	launchPart
	machineAuthPart
	forgePart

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
	// discoveryClassifier overrides the optional low-effort LLM classifier in tests (discovery_classifier.go).
	discoveryClassifier        DiscoveryClassifierFunc
	discoveryClassifierTimeout time.Duration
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
	}
	s.machineAuthPart.init(s)
	s.forgePart.init(cfg, st, box)
	s.launchPart.init(s, cfg)
	hub.bulkDial = s.attach.dialBulk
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
	s.registerCoreRoutes()
	s.registerAuthRoutes()
	s.registerNetworkRoutes()
	s.registerMachineScopeRoutes()
	s.registerWorkspaceFolderRoutes()
	s.registerPeopleRoutes()
	s.registerSubscriptionRoutes()
	s.registerPlacementRoutes()
	s.registerInterventionRoutes()
	s.registerProjectRoutes()
	s.registerObservedRoutes()
	s.registerMachinePolicyRoutes()
	s.registerLaunchRoutes()
	s.registerMachineAuthRoutes()
	s.registerWakeLockRoutes()
	s.registerAutopilotRoutes()
	s.registerDiscoveryRoutes()
	s.registerPushRoutes()
	s.mountModules()
	s.mountGitHost()
	s.mountRegistry()
	s.registerSurfaceRoutes()
	s.registerIssueRoutes()
	s.registerTrackerRoutes()
	s.registerQueueRoutes()
	s.registerUpdateRoutes()
	s.mountModule(clienterror.New(s.hub.logger, s.hub.version))
	s.registerAgentUpdateRoutes()
	s.registerForgeRoutes()
	s.registerTaskRoutes()
	s.registerSessionMoveRoutes()
	s.registerAuditRoutes()
	s.registerReviewRoutes()
	s.registerStorageRoutes()
	s.registerShellRoutes()
	s.registerEditorRoutes()
	s.registerTransferRoutes()
	s.registerDirectiveRoutes()
	s.registerQuestionRoutes()
	s.registerChatRoutes()
	s.registerFileViewerRoutes()
	s.registerSessionSaveRoutes()
	s.registerSocketRoutes()
	s.registerMCPRoutes()
	// Embedded Solid PWA static assets & SPA fallback
	s.mux.Handle("/", SPAHandler())
}

func (s *Server) requireBrowserAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.auth.Authenticate(r)
		if !ok {
			hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		// MCP credentials are for /mcp only: they never reach the REST API or sockets.
		if id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
			hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "MCP credentials only work on /mcp"})
			return
		}
		// Control actions are audited against the authenticated identity.
		r = r.WithContext(audit.WithActor(withIdentity(r.Context(), id), id.User, audit.RESTSource(r)))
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
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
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
	hubapi.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetFleet(w http.ResponseWriter, r *http.Request) {
	res, err := s.service.FleetStatus(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{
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
		"stalls":             s.hub.stalls.List(r.Context()),
		"reviews":            reviews,
		"directives":         directives,
		"machine_groups":     s.hub.machineGroups(r.Context()),
	})
}

func (s *Server) handleSetWorkerDefaultShell(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DefaultShell string `json:"default_shell"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	shell := strings.TrimSpace(body.DefaultShell)
	if shell != "" && !protocol.ValidTerminalShellID(shell) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown terminal shell: " + shell})
		return
	}
	s.setWorkerSetting(w, r, "default_shell", shell, func(ctx context.Context, id string) error {
		return s.store.SetWorkerDefaultShell(ctx, id, shell)
	})
}

func (s *Server) handleSetWorkerAgentsUseGitBash(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentsUseGitBash bool `json:"agents_use_git_bash"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	s.setWorkerSetting(w, r, "agents_use_git_bash", body.AgentsUseGitBash, func(ctx context.Context, id string) error {
		return s.store.SetWorkerAgentsUseGitBash(ctx, id, body.AgentsUseGitBash)
	})
}

// setWorkerSetting stores one per-machine setting with set, broadcasts the machine's
// view and answers {ok, key: value, worker}.
func (s *Server) setWorkerSetting(w http.ResponseWriter, r *http.Request, key string, value any, set func(context.Context, string) error) {
	id := r.PathValue("id")
	if err := set(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	view, err := s.hub.broadcastWorkerViewOf(r.Context(), id)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, key: value, "worker": view})
}

func (s *Server) handleDeleteWorker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var name, sid string
	wk, getErr := s.store.GetWorker(r.Context(), id)
	if getErr == nil {
		name, sid = wk.Name, wk.SID
	}
	connected := s.hub.IsWorkerConnected(id)
	var creds []machineauth.RemovedCred
	if getErr == nil && wk.Launch == store.LaunchManual {
		creds = s.machineAuth.RemovedCreds(r.Context(), id)
	}
	// The close code (4001) makes a connected syred uninstall itself and stop; the
	// attach loop ends with the record. The hub uninstalls it as well (below).
	s.hub.DisconnectWorker(id)
	s.attach.stop(id)
	// Its transfer key and grants are revoked and the other daemons drop its peer lines.
	if getErr == nil {
		s.hub.transfer.Revoke(r.Context(), id, sid)
	}
	// The chats on it can take no turn there any more: the user's sessions on issues
	// end (failed), before the tasks lose their machine.
	if getErr == nil {
		s.hub.endDirectChatSessionsOn(r.Context(), id)
	}
	if err := s.store.DeleteWorker(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastFleetUpdate(protocol.FleetKindWorkerDeleted, id)
	msg := "Removed worker"
	if name != "" {
		msg += " " + name
	}
	s.hub.recordAudit(r.Context(), store.AuditEvent{
		Action:    audit.WorkerRemove,
		WorkerID:  id,
		WorkerSID: sid,
		Message:   msg,
		MetaJSON:  audit.Meta(map[string]any{"name": name}),
	})
	if getErr == nil {
		if wk.Launch == store.LaunchGuest {
			// Outlives the request (keeping its audit actor); the hub's shutdown stops it.
			reqCtx := context.WithoutCancel(r.Context())
			s.hub.goBackground(func(hubCtx context.Context) {
				ctx, cancel := context.WithCancel(reqCtx)
				defer cancel()
				defer context.AfterFunc(hubCtx, cancel)()
				s.removeGuestProxy(ctx, wk)
			})
		} else {
			s.machineAuth.Uninstall(r.Context(), wk, connected, creds)
		}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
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
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "no online worker selected"})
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
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.FSListResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleSSHHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := sshutil.DiscoverHosts()
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"hosts": out})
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
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if _, err := sshutil.ParseTarget(body.Target); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// The hub attaches over SSH with its own key, which bootstrap allows (restricted to
	// `syred attach`): no machine credential.
	grant, err := s.hubKeyGrant(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, usage)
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"days": agentUseDays, "since": since.Format(time.RFC3339), "counts": counts})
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
	LLMProvider           string                  `json:"llm_provider"`
	LLMModel              string                  `json:"llm_model"`
	LLMBaseURL            string                  `json:"llm_base_url"`
	LLMAPIKeySet          bool                    `json:"llm_api_key_set"`
	DefaultAgent          string                  `json:"default_agent"`
	DefaultModel          string                  `json:"default_model"`
	LastUsedMachine       string                  `json:"last_used_machine"`
	LastUsedAgent         string                  `json:"last_used_agent"`
	LastUsedModel         string                  `json:"last_used_model"`
	DefaultPermissionMode protocol.PermissionMode `json:"default_permission_mode"`
	TerminalFontSize      int                     `json:"terminal_font_size"`
	ChatFontSize          int                     `json:"chat_font_size"`
	NotifySound           bool                    `json:"notify_sound"`
	NotifyDesktop         bool                    `json:"notify_desktop"`
	// VetoAckMinutes is how long a veto waits for the agent's acknowledgement before it
	// escalates in Needs you.
	VetoAckMinutes int `json:"veto_ack_minutes"`
	// DeviceIdleDays is how long a signed-in device may go unused before it must pair
	// again (sliding expiry).
	DeviceIdleDays int `json:"device_idle_days"`
	// Global delivery defaults (SYR-H50YW).
	DefaultDeliveryMode store.DeliveryMode `json:"default_delivery_mode"`
	DefaultMergeStyle   string             `json:"default_merge_style"`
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
	Stall stall.Settings `json:"stall"`
	// OrchestratorWorkerID is the machine new Orchestrator chats run on ("" = the hub's own).
	OrchestratorWorkerID string `json:"orchestrator_worker_id"`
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

	perm := protocol.PermissionMode(saved["default_permission_mode"])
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
		DefaultDeliveryMode:      store.DeliveryMode(saved[deliveryModeSetting]),
		DefaultMergeStyle:        textutil.FirstNonBlank(saved[mergeStyleSetting], store.MergeStyleSquash),
		IssueLeaseTTLSeconds:     int(s.hub.issueLeaseTTL(ctx).Seconds()),
		VerifyTimeoutSeconds:     int(s.hub.verifyTimeout(ctx).Seconds()),
		PulseDebounceSeconds:     int(s.hub.pulseDebounce(ctx).Seconds()),
		AutopilotGlobal:          s.hub.autopilotGlobal(ctx),
		DispatchUnit:             parseDispatchUnit(saved[dispatchUnitSetting]),
		EpicAffinity:             parseEpicAffinity(saved[epicAffinitySetting]),
		RoutingPolicy:            parseRoutingPolicy(saved[routingPolicySetting]),
		RecoveryPolicy:           mergeRecoveryPolicies(parseRecoveryPolicy(saved[recoveryPolicySetting]), nil),
		Stall:                    stall.SettingsFrom(saved),
		OrchestratorPolicyWrites: string(s.hub.directives.PolicyWrites(ctx)),
		OverrideSelfApprove:      s.hub.overrideSelfApprove(ctx),
		OrchestratorBackend:      store.ChatBackendAgent,
		OrchestratorChatID:       saved[orchestratorChatSetting],
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.buildSettingsResponse(r.Context()))
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body SettingsUpdate
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	// MCP-kind credentials never get here (requireBrowserAuth refuses them).
	if err := s.applySettings(r.Context(), body); err != nil {
		writeSettingsError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, s.buildSettingsResponse(r.Context()))
}

func (s *Server) resolveGitTarget(ctx context.Context, workerID, workdir, taskID string) (string, string, error) {
	workerID = ids.Resolve(ctx, s.store, ids.Machine, workerID)
	taskID = ids.Resolve(ctx, s.store, ids.Task, taskID)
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
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rpcCtx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgGitInspect, protocol.GitInspectRequest{Workdir: workdir})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitInspectResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleGitCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID string `json:"worker_id"`
		Workdir  string `json:"workdir"`
		TaskID   string `json:"task_id"`
		Message  string `json:"message"`
		StageAll *bool  `json:"stage_all"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	body.TaskID = ids.Resolve(r.Context(), s.store, ids.Task, body.TaskID)
	workerID, workdir, err := s.resolveGitTarget(r.Context(), body.WorkerID, body.Workdir, body.TaskID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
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
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitCommitResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
			Action:   audit.GitCommit,
			WorkerID: workerID,
			TaskID:   body.TaskID,
			Message:  "Git commit " + res.CommitSHA + ": " + textutil.EllipsizeBytes(textutil.FirstLine(body.Message), 200),
			MetaJSON: audit.Meta(map[string]any{"sha": res.CommitSHA, "workdir": workdir}),
		})
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleGitCheckoutCleanup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID string `json:"worker_id"`
		Workdir  string `json:"workdir"`
		TaskID   string `json:"task_id"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	workerID, workdir, err := s.resolveGitTarget(r.Context(), body.WorkerID, body.Workdir, body.TaskID)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rpcCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	env, err := s.hub.RequestWorker(rpcCtx, workerID, protocol.MsgGitCheckoutCleanup, protocol.GitCheckoutCleanupRequest{Workdir: workdir})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := protocol.DecodePayload[protocol.GitCheckoutCleanupResult](env)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	items, err := s.service.ListTasks(r.Context(), protocol.TaskStatus(q.Get("status")), q.Get("worker_id"), limit)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"tasks": items})
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req SessionRequest
	if !hubapi.DecodeJSON(w, r, &req) {
		return
	}
	res, tk, err := s.service.DispatchSession(r.Context(), req)
	if err != nil {
		// The new task's issue was created but the session didn't start: say which
		// issue, so the dialog retries on it instead of creating another.
		if nde := (*NewTaskDispatchError)(nil); errors.As(err, &nde) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error(), "issue_id": tk.ID, "issue_sid": tk.SID})
			return
		}
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wait := strings.EqualFold(r.URL.Query().Get("wait"), "true") || r.URL.Query().Get("wait") == "1"
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeout"))

	res, err := s.service.GetTaskResult(r.Context(), id, wait, timeout)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleSteerTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		InputText     string `json:"input_text"`
		AppendNewline *bool  `json:"append_newline"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	appendNL := true
	if body.AppendNewline != nil {
		appendNL = *body.AppendNewline
	}
	res, err := s.service.SteerTask(r.Context(), id, body.InputText, appendNL)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		GraceS int `json:"grace_s"`
	}
	if hubapi.HasBody(r) && !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	res, err := s.service.CancelTaskWithGrace(r.Context(), id, body.GraceS)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
			return
		}
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleTaskEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	afterID, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.store.ListEvents(r.Context(), id, afterID, limit)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if events == nil {
		events = []store.TaskEvent{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleListChatSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListChatSessions(r.Context(), 50)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sessions == nil {
		sessions = []store.ChatSession{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleListChatMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	msgs, err := s.store.ListChatMessages(r.Context(), id)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if msgs == nil {
		msgs = []store.ChatMessage{}
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// attachmentUpload is one uploaded attachment: the machine and session it is for, its
// name, and its raw bytes.
type attachmentUpload struct {
	workerID  string
	sessionID string
	filename  string
	rawBytes  []byte
}

func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	var up attachmentUpload
	var ok bool
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		up, ok = readMultipartAttachment(w, r)
	} else {
		up, ok = readJSONAttachment(w, r)
	}
	if !ok {
		return
	}
	// Resolve target worker (explicit -> localhost -> first online worker).
	if up.workerID == "" {
		up.workerID = s.defaultAttachmentWorker(r.Context())
	}
	if up.workerID != "" && s.hub.IsWorkerConnected(up.workerID) {
		s.uploadAttachmentToWorker(w, r, up)
		return
	}
	// Local controller fallback when no worker daemon is currently connected.
	s.saveLocalAttachment(w, up)
}

// readMultipartAttachment reads a multipart upload's machine, session and file; false
// when it answered an error.
func readMultipartAttachment(w http.ResponseWriter, r *http.Request) (attachmentUpload, bool) {
	var up attachmentUpload
	if err := r.ParseMultipartForm(worker.MaxAttachmentBytes + 1024*1024); err != nil {
		if isBodyTooLarge(err) {
			hubapi.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return up, false
		}
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart upload: " + err.Error()})
		return up, false
	}
	up.workerID = strings.TrimSpace(r.FormValue("worker_id"))
	up.sessionID = strings.TrimSpace(r.FormValue("session_id"))
	file, hdr, err := r.FormFile("file")
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field"})
		return up, false
	}
	defer file.Close()
	limited := io.LimitReader(file, worker.MaxAttachmentBytes+1)
	up.rawBytes, err = io.ReadAll(limited)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return up, false
	}
	if len(up.rawBytes) > worker.MaxAttachmentBytes {
		hubapi.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 12 MiB limit"})
		return up, false
	}
	up.filename = hdr.Filename
	return up, true
}

// readJSONAttachment reads a JSON upload's machine, session and base64 file; false when
// it answered an error.
func readJSONAttachment(w http.ResponseWriter, r *http.Request) (attachmentUpload, bool) {
	var body struct {
		WorkerID   string `json:"worker_id"`
		SessionID  string `json:"session_id"`
		Filename   string `json:"filename"`
		DataBase64 string `json:"data_base64"`
	}
	if !hubapi.DecodeJSON(w, r, &body) {
		return attachmentUpload{}, false
	}
	up := attachmentUpload{
		workerID:  strings.TrimSpace(body.WorkerID),
		sessionID: strings.TrimSpace(body.SessionID),
		filename:  strings.TrimSpace(body.Filename),
	}
	var err error
	up.rawBytes, err = base64.StdEncoding.DecodeString(strings.TrimSpace(body.DataBase64))
	if err != nil || len(up.rawBytes) == 0 {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or empty base64 file data"})
		return up, false
	}
	if len(up.rawBytes) > worker.MaxAttachmentBytes {
		hubapi.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 12 MiB limit"})
		return up, false
	}
	return up, true
}

// defaultAttachmentWorker is the machine an upload naming none goes to: a connected
// local machine, else the first connected one ("" when none is).
func (s *Server) defaultAttachmentWorker(ctx context.Context) string {
	workers, _ := s.store.ListWorkers(ctx)
	for _, wk := range workers {
		if wk.Status == store.WorkerOnline && s.hub.IsWorkerConnected(wk.ID) &&
			(strings.EqualFold(wk.Name, "localhost") || strings.EqualFold(wk.HostGroup, "localhost") || wk.Tags["local"] == "true") {
			return wk.ID
		}
	}
	for _, wk := range workers {
		if wk.Status == store.WorkerOnline && s.hub.IsWorkerConnected(wk.ID) {
			return wk.ID
		}
	}
	return ""
}

// uploadAttachmentToWorker streams the upload to its machine over the uncompressed bulk
// channel and answers where it was saved, staging it when it is an image.
func (s *Server) uploadAttachmentToWorker(w http.ResponseWriter, r *http.Request, up attachmentUpload) {
	streamCtx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	done, err := s.hub.PushStream(streamCtx, up.workerID, protocol.StreamOpen{
		Kind:      protocol.StreamKindFileUpload,
		SessionID: up.sessionID,
		Filename:  up.filename,
		Size:      int64(len(up.rawBytes)),
	}, up.rawBytes, bytes.NewReader(up.rawBytes))
	if err != nil {
		if done.Error != "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, done)
			return
		}
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	out := map[string]any{
		"ok":          true,
		"worker_id":   up.workerID,
		"remote_path": done.RemotePath,
		"filename":    done.Filename,
		"size":        done.Size,
	}
	if mt, ok := s.hub.stagedImages.Stage(done.RemotePath, done.Filename, up.rawBytes); ok {
		out["is_image"] = true
		out["media_type"] = mt
	}
	hubapi.WriteJSON(w, http.StatusCreated, out)
}

// saveLocalAttachment saves the upload in the hub's own scratch directory and answers
// where, staging it when it is an image.
func (s *Server) saveLocalAttachment(w http.ResponseWriter, up attachmentUpload) {
	savedPath, err := worker.SaveScratchAttachment("", up.sessionID, up.filename, up.rawBytes)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	safeName := worker.SanitizeAttachmentFilename(up.filename)
	out := map[string]any{
		"ok":          true,
		"worker_id":   "controller-local",
		"remote_path": savedPath,
		"filename":    safeName,
		"size":        int64(len(up.rawBytes)),
	}
	if mt, ok := s.hub.stagedImages.Stage(savedPath, safeName, up.rawBytes); ok {
		out["is_image"] = true
		out["media_type"] = mt
	}
	hubapi.WriteJSON(w, http.StatusCreated, out)
}

func (s *Server) handleWorkerWS(w http.ResponseWriter, r *http.Request) {
	// syred never sends an Origin; a browser always does on a websocket. Without this a
	// web page could register as a machine under --no-auth and receive task prompts and
	// credential leases.
	if r.Header.Get("Origin") != "" {
		s.logger.Warn("rejected browser /ws/worker upgrade", "origin", r.Header.Get("Origin"), "host", r.Host)
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "machines connect without an Origin"})
		return
	}
	bound, ok := s.machineAuth.Authenticate(r)
	if !ok {
		hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid machine credential"})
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
	if bound.Removed != nil {
		// A manual machine removed while offline: 4001 makes it uninstall itself.
		s.machineAuth.RemovedReconnected(r.Context(), *bound.Removed)
		_ = conn.Close(websocket.StatusCode(protocol.WSCloseWorkerRemoved), "worker removed from fleet")
		return
	}
	ctx := withWorkerHubBase(withWorkerLoopback(r.Context(), auth.IsLoopbackRemote(r) && !auth.Proxied(r)), dialedBase(r))
	if bound.WorkerID != "" {
		ctx = machineauth.WithBound(ctx, bound)
	}
	s.hub.ServeWorkerConn(ctx, conn, raw)
}

func (s *Server) handleWorkerBulkWS(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" {
		s.logger.Warn("rejected browser /ws/worker/bulk upgrade", "origin", r.Header.Get("Origin"), "host", r.Host)
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "machines connect without an Origin"})
		return
	}
	bound, ok := s.machineAuth.Authenticate(r)
	if !ok {
		hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid machine credential"})
		return
	}
	if bound.Removed != nil {
		hubapi.WriteJSON(w, http.StatusGone, map[string]string{"error": "worker removed from fleet"})
		return
	}
	s.hub.HandleWorkerBulkUpgrade(w, r, bound, true)
}

func (s *Server) handleClientWS(w http.ResponseWriter, r *http.Request) {
	id, ok := s.auth.Authenticate(r)
	if !ok {
		hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		return
	}
	if id.Device != nil && id.Device.Kind == store.DeviceKindMCP {
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "MCP credentials only work on /mcp"})
		return
	}
	// Browser sockets carry ambient cookie credentials, so the Origin must be this
	// controller (request Host) or an explicitly configured origin. Non-browser
	// clients that send no Origin are unaffected.
	if allowed, _ := checkOrigin(r, s.originPatterns); !allowed {
		s.logger.Warn("rejected cross-origin /ws/client upgrade", "origin", r.Header.Get("Origin"), "host", r.Host)
		hubapi.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin websocket rejected"})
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

// registerCoreRoutes registers the hub shell's own routes: health, the fleet view, machine settings, files, SSH, usage, settings, git and attachments.
func (s *Server) registerCoreRoutes() {
	// Health
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	// Fleet & Tasks REST API (protected by browser/token auth)
	s.mux.Handle("GET /api/fleet", s.requireBrowserAuth(s.handleGetFleet))
	s.mux.Handle("DELETE /api/workers/{id}", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleDeleteWorker)))
	s.mux.Handle("PUT /api/workers/{id}/default-shell", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleSetWorkerDefaultShell)))
	s.mux.Handle("PUT /api/workers/{id}/agents-use-git-bash", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleSetWorkerAgentsUseGitBash)))
	s.mux.Handle("GET /api/fs/list", s.requireBrowserAuth(s.handleFSList))
	s.mux.Handle("GET /api/ssh/hosts", s.requireBrowserAuth(s.handleSSHHosts))
	s.mux.Handle("POST /api/ssh/bootstrap", s.requireBrowserAuth(s.handleSSHBootstrap))
	s.mux.Handle("GET /api/usage", s.requireBrowserAuth(s.handleGetUsage))
	s.mux.Handle("GET /api/usage/agents", s.requireBrowserAuth(s.handleAgentUse))
	s.mux.Handle("GET /api/settings", s.requireBrowserAuth(s.handleGetSettings))
	s.mux.Handle("PUT /api/settings", s.requireBrowserAuth(s.handleUpdateSettings))
	s.mux.Handle("GET /api/git/inspect", s.requireBrowserAuth(s.handleGitInspect))
	s.mux.Handle("POST /api/git/commit", s.requireBrowserAuth(s.handleGitCommit))
	s.mux.Handle("POST /api/git/checkout/cleanup", s.requireBrowserAuth(s.handleGitCheckoutCleanup))
	s.mux.Handle("GET /api/tasks/{id}/nodes/{node}", s.requireBrowserAuth(s.byRef(ids.Task, s.handleNodeDetail)))
	s.mux.Handle("GET /api/chats/{id}/nodes/{node}", s.requireBrowserAuth(s.byRef(ids.Chat, s.handleChatNodeDetail)))
	s.mux.Handle("POST /api/attachments", s.requireBrowserAuth(s.handleUploadAttachment))
}

// registerTaskRoutes registers the task routes: list, create, read, steer, cancel, events and scrollback.
func (s *Server) registerTaskRoutes() {
	s.mux.Handle("GET /api/tasks", s.requireBrowserAuth(s.handleListTasks))
	s.mux.Handle("POST /api/tasks", s.requireBrowserAuth(s.handleCreateTask))
	s.mux.Handle("GET /api/tasks/{id}", s.requireBrowserAuth(s.byRef(ids.Task, s.handleGetTask)))
	s.mux.Handle("POST /api/tasks/{id}/steer", s.requireBrowserAuth(s.byRef(ids.Task, s.handleSteerTask)))
	s.mux.Handle("POST /api/tasks/{id}/cancel", s.requireBrowserAuth(s.byRef(ids.Task, s.handleCancelTask)))
	s.mux.Handle("GET /api/tasks/{id}/scrollback", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTerminalScrollback)))
	s.mux.Handle("GET /api/tasks/{id}/events", s.requireBrowserAuth(s.byRef(ids.Task, s.handleTaskEvents)))
}

// registerSocketRoutes registers the worker and browser WebSocket endpoints.
func (s *Server) registerSocketRoutes() {
	// WebSocket endpoints
	s.mux.HandleFunc("GET /ws/worker", s.handleWorkerWS)
	s.mux.HandleFunc("GET "+protocol.BulkWorkerPath, s.handleWorkerBulkWS)
	s.mux.HandleFunc("GET /ws/client", s.handleClientWS)
}

// registerMCPRoutes registers the Streamable HTTP / SSE MCP endpoints when they are enabled.
func (s *Server) registerMCPRoutes() {
	if s.cfg.EnableMCPHTTP {
		// One MCP server for every authenticated caller (recovery key, any device
		// credential, --no-auth): all of them get the same tools. MCP-kind device
		// credentials differ only in being refused everywhere but /mcp and /mcp/issues.
		mcpSrv := fleetapi.NewMCPServer(serverControlPlane{FleetService: s.service}, s.version, s.orch)
		s.mcpServers = append(s.mcpServers, mcpSrv)
		mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server { return mcpSrv }, nil)
		s.mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := s.auth.AuthenticateMCP(r)
			if !ok {
				hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			r = r.WithContext(audit.WithActor(withIdentity(r.Context(), id), id.User, audit.SourceMCP))
			mcpHandler.ServeHTTP(w, r)
		}))

		// Universal issue-bus + ephemeral signal MCP endpoint for external and standalone agents.
		issueMCPHandler, issueMCPSrv := s.hub.IssueMCPHTTPHandler(s.version, IssueMCPOptions{IncludeSignals: true})
		s.mcpServers = append(s.mcpServers, issueMCPSrv)
		s.mux.Handle("/mcp/issues", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := s.auth.AuthenticateMCP(r)
			if !ok {
				hubapi.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			r = r.WithContext(audit.WithActor(withIdentity(r.Context(), id), id.User, audit.SourceMCP))
			issueMCPHandler.ServeHTTP(w, r)
		}))
	}
}
