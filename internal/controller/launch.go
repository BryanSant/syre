package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/sshutil"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
)

// launchPart is the Server state of starting daemons and attaching to them.
type launchPart struct {
	// launch starts syred on the hub's machine and on SSH hosts.
	launch *launcher
	// attach keeps the hub-dialed links to ssh and local machines (transport.go).
	attach *attacher
	// daemonStatus keeps the answers of machines asked why syred is not running.
	daemonStatus daemonStatusCache
}

// init creates the launcher and the attacher.
func (p *launchPart) init(s *Server, cfg config.ControllerConfig) {
	p.launch = newLauncher(cfg.SyredHome)
	p.attach = newAttacher(s)
}

// The hub starts syred itself on the machines it was told to manage: its own host
// ("local", via `syred install`) and SSH hosts ("ssh", via
// sshutil.BootstrapRemoteWorker, which runs the remote `syred install` and allows the
// hub key). Both run syred without a controller URL, serving the hub on its local
// socket, and the hub attaches to them (transport.go). A machine row records how
// (workers.launch), so the hub restarts a configured daemon that is down on a host it
// can reach (restart.go). It never starts a second daemon for a machine that is
// connected.

// setupCompletedSetting marks first-run setup as done (a host was added, or the user
// dismissed the Add Machine dialog), so the web app stops opening it automatically.
const setupCompletedSetting = "setup_completed"

// InstallDryRunEnv, when set to a true value, keeps the hub from registering any service:
// starting the local syred runs `syred install --dry-run` (which validates the
// arguments and changes nothing) and then runs the daemon as a child process for the
// hub's lifetime. The e2e suite sets it so tests never install a real service.
const InstallDryRunEnv = install.DryRunEnv

// launcher holds the hub's process-starting dependencies; tests replace them.
type launcher struct {
	// syredHome is the Syre home of this machine's syred ("" = its default, ~/.syre).
	syredHome string
	// runner runs local commands (`syred id`, `syred install`).
	runner install.Runner
	// findSyred locates this machine's syred binary ("" when there is none).
	findSyred func() string
	// bootstrap runs the SSH install/start path.
	bootstrap func(context.Context, sshutil.BootstrapOptions) sshutil.BootstrapResult
	// uninstallRemote runs `syred uninstall --worker <id> --hub <hub id>` on a removed
	// ssh machine over the user's SSH (target, hub id, worker id) and returns its output.
	uninstallRemote func(ctx context.Context, target, hubID, workerID string) (string, error)
	// statusRemote runs `syred status --json --name <name>` on an ssh machine over the
	// user's SSH (sshutil.StatusRemote).
	statusRemote func(ctx context.Context, target, name string) (string, error)
	// startChild runs a local daemon as a hub child process (dry-run mode only), with
	// stdin as its standard input.
	startChild func(ctx context.Context, exe string, args []string, stdin string) error
	hostname   func() string
	// connectTimeout bounds the wait for a started daemon's worker.hello.
	connectTimeout time.Duration
	dryRun         bool
	// stopped reports a `syred stop` of this machine's syred (nil: its stop marker).
	stopped func() bool
	// failure is why this machine's syred named name is not running, as it recorded it
	// at or after since (running.LastFailure; nil: its home's records).
	failure func(name string, since time.Time) (running.Failure, bool)
	// refusal is the standing refusal of this machine's syred named name (nil: its home's
	// refusal marker, while the file it refused is unchanged).
	refusal func(name string) (running.Refused, bool)

	mu       sync.Mutex
	inFlight map[string]bool // worker id -> a start is running
	// localIDs caches `syred id` per syred path and hostname: a machine's worker id is
	// stable, and GET /api/setup asks for it on every call.
	localIDs map[localIDKey]string
}

type localIDKey struct{ syred, hostname string }

// localWorkerID is the worker id `syred id --name hostname` prints for the syred at
// path, run once per path and hostname.
func (l *launcher) localWorkerID(ctx context.Context, path, hostname string) (string, error) {
	key := localIDKey{path, hostname}
	l.mu.Lock()
	id, ok := l.localIDs[key]
	l.mu.Unlock()
	if ok {
		return id, nil
	}
	idCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	out, err := l.runner.Run(idCtx, "", path, "id", "--name", hostname)
	cancel()
	if err != nil {
		return "", fmt.Errorf("syred id failed (is %s from this Syre build?): %w", path, err)
	}
	m := uuidRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("syred id printed no worker id: %q", strings.TrimSpace(out))
	}
	id = strings.ToLower(m[1])
	l.mu.Lock()
	if l.localIDs == nil {
		l.localIDs = map[localIDKey]string{}
	}
	l.localIDs[key] = id
	l.mu.Unlock()
	return id, nil
}

// newLauncher returns the hub's launcher. syredHome is the Syre home of this machine's
// syred (hub.toml syred_home / $SYRED_HOME): "" keeps that syred's default, ~/.syre.
// The hub's own home is never passed on (SYR-9CXHJ): every local syred command runs
// with syrehome.SyredEnv.
func newLauncher(syredHome string) *launcher {
	env := func() []string { return syrehome.SyredEnv(os.Environ(), syredHome) }
	return &launcher{
		syredHome:       syredHome,
		runner:          install.ExecRunner{Env: env},
		findSyred:       func() string { return sshutil.FindSyred(runtime.GOOS, runtime.GOARCH) },
		bootstrap:       sshutil.BootstrapRemoteWorker,
		uninstallRemote: sshutil.UninstallRemote,
		statusRemote:    sshutil.StatusRemote,
		startChild: func(ctx context.Context, exe string, args []string, stdin string) error {
			return startChildDaemon(ctx, exe, args, stdin, env())
		},
		hostname:       func() string { h, _ := os.Hostname(); return h },
		connectTimeout: 45 * time.Second,
		dryRun:         envTrue(os.Getenv(InstallDryRunEnv)),
		inFlight:       map[string]bool{},
	}
}

func envTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// localStopped reports whether this machine's syred was stopped by `syred stop` or
// `syre stop --all` (the stop marker in its home), so the hub does not restart it.
func (l *launcher) localStopped() bool {
	if l.stopped != nil {
		return l.stopped()
	}
	_, ok := running.ReadStopped(syrehome.SyredStateDir(l.syredHome), running.KindSyred)
	return ok
}

// localInstance is the instance of this machine's syred named name (`syred install
// --name <name>`).
func (l *launcher) localInstance(name string) string {
	return install.InstanceFor(name, l.hostname())
}

// localFailure is why this machine's syred named name is not running (see failure).
func (l *launcher) localFailure(name string, since time.Time) (running.Failure, bool) {
	if l.failure != nil {
		return l.failure(name, since)
	}
	return running.LastFailure(running.OSProcs{}, syrehome.SyredStateDir(l.syredHome), running.KindSyred, l.localInstance(name), since)
}

// localRefusal is the refusal of this machine's syred named name that still stands:
// restarting it (`syred install` clears the marker) only makes it refuse again.
func (l *launcher) localRefusal(name string) (running.Refused, bool) {
	if l.refusal != nil {
		return l.refusal(name)
	}
	r, ok := running.ReadRefused(syrehome.SyredStateDir(l.syredHome), running.KindSyred, l.localInstance(name))
	if !ok || (r.Data != "" && !r.DataUnchanged()) {
		return running.Refused{}, false
	}
	return r, true
}

// begin claims workerID's start. release ends the claim; it is safe to call more than
// once (a start ends early, before its failure shows, and again on exit) and never
// ends a later start's claim.
func (l *launcher) begin(workerID string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight[workerID] {
		return nil, false
	}
	l.inFlight[workerID] = true
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.inFlight, workerID)
	}), true
}

// starting reports whether a start of workerID is running.
func (l *launcher) starting(workerID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inFlight[workerID]
}

// startChildDaemon runs syred as a child of the hub until ctx ends (dry-run mode), with
// environment env.
func startChildDaemon(ctx context.Context, exe string, args []string, stdin string, env []string) error {
	cmd := executil.CommandContext(ctx, exe, args...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// sameHost compares hostnames, ignoring case and any domain suffix.
func sameHost(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	sa, _, _ := strings.Cut(a, ".")
	sb, _, _ := strings.Cut(b, ".")
	return strings.EqualFold(sa, sb)
}

// localConnectedWorker returns the id of a connected daemon on the hub's own machine:
// wantID if it is connected, else one that connected over loopback and reports this
// hostname (as its OS hostname or its name), which covers a daemon run with --name.
func (h *Hub) localConnectedWorker(wantID, hostname string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if wantID != "" {
		if _, ok := h.workers[wantID]; ok {
			return wantID
		}
	}
	for id, wc := range h.workers {
		if wc.loopback && (sameHost(wc.hostname, hostname) || sameHost(wc.name, hostname) || sameHost(wc.hostGroup, hostname)) {
			return id
		}
	}
	return ""
}

// listenAddr is the address the hub's HTTP server is bound to (SetListenAddr), else
// the configured one.
func (s *Server) listenAddr() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.cfg.ListenAddr
}

// SetListenAddr records the address the HTTP server listens on (join links use its
// port).
func (s *Server) SetListenAddr(addr string) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.boundAddr = addr
}

// syredNotFoundFix tells the user how to make syred available to the hub.
func syredNotFoundFix() string {
	exe := "syred"
	if runtime.GOOS == "windows" {
		exe = "syred.exe"
	}
	return fmt.Sprintf("Put %s next to the syre binary or on the hub's PATH (make build puts both in bin/), then reload.", exe)
}

var uuidRe = regexp.MustCompile(`(?m)^\s*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\s*$`)

// LocalHost describes the hub's own machine for first-run setup.
type LocalHost struct {
	Hostname   string `json:"hostname"`
	SyredPath  string `json:"syred_path,omitempty"`
	SyredFound bool   `json:"syred_found"`
	// Fix explains how to make syred available when it was not found.
	Fix string `json:"fix,omitempty"`
	// WorkerID is the identity a local daemon has (or will have): `syred id`, or the
	// id of a connected daemon on this machine.
	WorkerID  string `json:"worker_id,omitempty"`
	WorkerSID string `json:"worker_sid,omitempty"`
	// Connected: a daemon on this machine is connected, so adding it only attaches.
	Connected bool `json:"connected"`
	// Added: the hub already starts this machine's daemon (launch = local).
	Added       bool   `json:"added"`
	LaunchState string `json:"launch_state,omitempty"`
	LaunchError string `json:"launch_error,omitempty"`
	// Error reports a failing `syred id`.
	Error string `json:"error,omitempty"`
}

// detectLocal finds this machine's syred and its identity, and whether it is running.
func (s *Server) detectLocal(ctx context.Context) LocalHost {
	l := s.launch
	v := LocalHost{Hostname: l.hostname()}
	v.SyredPath = l.findSyred()
	v.SyredFound = v.SyredPath != ""
	if !v.SyredFound {
		v.Fix = syredNotFoundFix()
	} else {
		id, err := l.localWorkerID(ctx, v.SyredPath, v.Hostname)
		if err != nil {
			v.Error = err.Error()
		}
		v.WorkerID = id
	}
	if id := s.hub.localConnectedWorker(v.WorkerID, v.Hostname); id != "" {
		v.WorkerID, v.Connected = id, true
	}
	if v.WorkerID != "" {
		if w, err := s.store.GetWorker(ctx, v.WorkerID); err == nil {
			v.WorkerSID = w.SID
			v.Added = w.Launch == store.LaunchLocal
			v.LaunchState, v.LaunchError = w.LaunchState, w.LaunchError
		}
	}
	return v
}

// LocalWSLInfo describes the local Windows user's default WSL distro (Tier 0 discovery).
type LocalWSLInfo struct {
	Distro    string `json:"distro"`
	Added     bool   `json:"added"`
	Connected bool   `json:"connected"`
	WorkerID  string `json:"worker_id,omitempty"`
	WorkerSID string `json:"worker_sid,omitempty"`
}

// SetupStatus is GET /api/setup.
type SetupStatus struct {
	// NeedsSetup: first run (setup neither completed nor dismissed, and no machine but the
	// hub's own).
	NeedsSetup      bool          `json:"needs_setup"`
	Local           LocalHost     `json:"local"`
	LocalWSLDefault *LocalWSLInfo `json:"local_wsl_default,omitempty"`
}

func (s *Server) handleGetSetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	saved, err := s.store.GetAllSettings(ctx)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	local := s.detectLocal(ctx)
	hubapi.WriteJSON(w, http.StatusOK, SetupStatus{
		NeedsSetup:      saved[setupCompletedSetting] != "true" && !hasOtherMachine(workers, local.WorkerID),
		Local:           local,
		LocalWSLDefault: s.detectLocalWSL(ctx, workers),
	})
}

// hasOtherMachine reports whether the fleet has a machine besides the hub's own (local,
// connected by `syre setup` before the app first opens): first run is over once one
// joined.
func hasOtherMachine(workers []store.Worker, localID string) bool {
	for _, w := range workers {
		if w.ID != localID && w.Launch != store.LaunchLocal {
			return true
		}
	}
	return false
}

func (s *Server) markSetupCompleted(ctx context.Context) {
	if err := s.store.SetSettings(ctx, map[string]string{setupCompletedSetting: "true"}); err != nil {
		s.logger.Warn("could not record first-run setup as completed", "err", err)
	}
}

func (s *Server) handleDismissSetup(w http.ResponseWriter, r *http.Request) {
	s.markSetupCompleted(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAddLocalWorker adds the hub's own machine: it attaches a daemon that is already
// connected, or starts one with `syred install`. The start runs in the background;
// fleet updates report its launch_state until the machine is online.
func (s *Server) handleAddLocalWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := s.detectLocal(ctx)
	if v.Connected {
		row, err := s.store.EnsureWorker(ctx, store.Worker{ID: v.WorkerID, Launch: store.LaunchLocal})
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		s.forgetRemoval(ctx, row.ID)
		s.markSetupCompleted(ctx)
		s.hub.broadcastWorkerView(ctx, row.ID)
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{"worker_id": row.ID, "worker_sid": row.SID, "state": "connected"})
		return
	}
	if !v.SyredFound {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "syred not found on this machine. " + v.Fix})
		return
	}
	if v.WorkerID == "" {
		hubapi.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": v.Error})
		return
	}
	row, err := s.store.EnsureWorker(ctx, store.Worker{
		ID: v.WorkerID, Name: v.Hostname, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Launch: store.LaunchLocal,
	})
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.forgetRemoval(ctx, row.ID)
	s.markSetupCompleted(ctx)
	if err := s.startWorker(ctx, row); err != nil && !errors.Is(err, errAlreadyStarting) {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, map[string]any{"worker_id": row.ID, "worker_sid": row.SID, "state": store.LaunchStateStarting})
}

// handleStartWorker retries starting a configured machine's daemon.
func (s *Server) handleStartWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	row, err := s.store.GetWorker(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "worker not found"})
		return
	} else if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if row.Launch == store.LaunchManual {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": "the hub does not start this machine's syred (it was started by hand); start it on that machine"})
		return
	}
	if s.hub.IsWorkerConnected(row.ID) {
		hubapi.WriteJSON(w, http.StatusOK, map[string]any{"worker_id": row.ID, "state": "connected"})
		return
	}
	switch err := s.startWorker(ctx, row); {
	case errors.Is(err, errAlreadyStarting):
		hubapi.WriteJSON(w, http.StatusAccepted, map[string]any{"worker_id": row.ID, "state": store.LaunchStateStarting})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusAccepted, map[string]any{"worker_id": row.ID, "state": store.LaunchStateStarting})
	}
}

var errAlreadyStarting = errors.New("a start is already in progress for this machine")

// startWorker starts w's daemon in the background according to w.Launch, unless it is
// connected or already being started. Progress is recorded in launch_state and pushed
// to browsers.
func (s *Server) startWorker(ctx context.Context, w store.Worker) error {
	if s.hub.IsWorkerConnected(w.ID) {
		return nil
	}
	release, ok := s.launch.begin(w.ID)
	if !ok {
		return errAlreadyStarting
	}
	s.setLaunchState(ctx, w.ID, store.LaunchStateStarting, "")
	started := s.hub.goBackground(func(hctx context.Context) {
		defer release()
		waitID, deferred, err := w.ID, "", error(nil)
		var failed func() (running.Failure, bool)
		switch w.Launch {
		case store.LaunchLocal:
			since := time.Now()
			err = s.startLocal(hctx, w)
			name := s.localName(w)
			failed = func() (running.Failure, bool) { return s.launch.localFailure(name, since) }
		case store.LaunchSSH:
			waitID, deferred, err = s.startSSH(hctx, w)
		case store.LaunchGuest:
			err = s.startGuest(hctx, w)
		default:
			err = fmt.Errorf("unknown launch mode %q", w.Launch)
		}
		if err != nil {
			s.logger.Warn("starting syred failed", "worker_id", w.ID, "launch", w.Launch, "err", err)
			// The start is over before its failure shows: Start pressed the moment it
			// fails starts again instead of finding this start still in flight.
			release()
			s.setLaunchState(hctx, waitID, store.LaunchStateFailed, err.Error())
			return
		}
		// The daemon is coming up: attach now rather than after the loop's backoff.
		s.attach.poke(waitID)
		s.awaitConnect(hctx, waitID, deferred, failed, release)
	})
	if !started {
		release()
		return errors.New("hub is shutting down")
	}
	return nil
}

// awaitConnect waits (bounded) for workerID's hello and records the outcome. deferred,
// when set, is the reason a missing connection is expected (a Windows logon task that
// starts at the next login). failed, when set, says whether the daemon has already
// ended, and why (running.LastFailure of the syred on the hub's own machine): the wait
// stops there, with the daemon's own reason, instead of running out. release ends the
// start's claim before a failure is recorded, so Start pressed then starts again.
func (s *Server) awaitConnect(ctx context.Context, workerID, deferred string, failed func() (running.Failure, bool), release func()) {
	deadline := time.NewTimer(s.launch.connectTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if s.hub.IsWorkerConnected(workerID) {
			// The hello already cleared launch_state; make sure a race cannot leave it.
			if w, err := s.store.GetWorker(ctx, workerID); err == nil && w.LaunchState != store.LaunchStateNone {
				s.setLaunchState(ctx, workerID, store.LaunchStateNone, "")
			}
			return
		}
		if failed != nil {
			if f, ok := failed(); ok {
				release() // over before the failure shows
				s.setLaunchState(ctx, workerID, store.LaunchStateFailed, f.Message("syred"))
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			msg := deferred
			if msg == "" {
				msg = fmt.Sprintf("syred was started but has not connected within %s; check `syred status` and its logs on that machine", s.launch.connectTimeout)
			}
			release() // over before the failure shows
			s.setLaunchState(ctx, workerID, store.LaunchStateFailed, msg)
			return
		case <-tick.C:
		}
	}
}

func (s *Server) setLaunchState(ctx context.Context, workerID, state, msg string) {
	if err := s.store.SetWorkerLaunchState(ctx, workerID, state, msg, time.Now().UTC()); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.logger.Warn("record launch state failed", "worker_id", workerID, "err", err)
		}
		return
	}
	s.hub.broadcastWorkerView(ctx, workerID)
}

// startLocal runs `syred install` for the hub's own machine (idempotent: a reinstall
// updates and restarts the existing registration). The daemon serves the hub on its
// local socket, which the hub dials directly: no credential, no SSH.
func (s *Server) startLocal(ctx context.Context, w store.Worker) error {
	l := s.launch
	exe := l.findSyred()
	if exe == "" {
		return errors.New("syred not found on this machine. " + syredNotFoundFix())
	}
	name := s.localName(w)
	args := []string{"install", "--name", name}
	if l.dryRun {
		args = append(args, "--dry-run")
	}
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := l.runner.Run(runCtx, "", exe, args...); err != nil {
		return fmt.Errorf("syred install: %w", err)
	}
	if l.dryRun {
		// Dry run: nothing was registered; run the daemon as a hub child instead.
		if err := l.startChild(ctx, exe, []string{"run", "--name", name}, ""); err != nil {
			return err
		}
	}
	s.attach.ensure(w)
	return nil
}

// localName is the --name of the syred on the hub's machine for w (its name, else this
// host's).
func (s *Server) localName(w store.Worker) string {
	if w.Name != "" {
		return w.Name
	}
	return s.launch.hostname()
}

// releaseCacheDir returns the hub's compressed release archive cache directory
// (<DataDir>/updates), shared with the self-updater so downloaded daemon archives
// are reused across machines and pruned with releases.
func (s *Server) releaseCacheDir() string {
	if s.hub != nil && s.hub.updates != nil {
		s.hub.updates.mu.Lock()
		dir := s.hub.updates.host.DataDir
		s.hub.updates.mu.Unlock()
		if dir != "" {
			return filepath.Join(dir, "updates")
		}
	}
	s.cfgMu.RLock()
	dbPath := s.cfg.DBPath
	s.cfgMu.RUnlock()
	if dbPath != "" {
		return filepath.Join(filepath.Dir(dbPath), "updates")
	}
	return ""
}

// startSSH re-runs the SSH install/start path for w (the binary is copied when the host
// lacks it or has another build) and re-allows the hub key. It returns the id to wait for
// (the remote daemon's, normally w.ID) and, for a Windows logon task that starts at the
// next login, why it may not connect.
func (s *Server) startSSH(ctx context.Context, w store.Worker) (string, string, error) {
	if w.SSHTarget == "" {
		return w.ID, "", errors.New("no SSH target recorded for this machine; add it again from Add machine")
	}
	grant, err := s.hubKeyGrant(ctx)
	if err != nil {
		return w.ID, "", err
	}
	res := s.launch.bootstrap(ctx, sshutil.BootstrapOptions{
		Target:     w.SSHTarget,
		HubKey:     grant,
		HubVersion: s.version,
		CacheDir:   s.releaseCacheDir(),
		Logger:     s.logger,
	})
	if !res.OK {
		return w.ID, "", errors.New(res.Error)
	}
	waitID := w.ID
	if res.WorkerID != "" && res.WorkerID != w.ID {
		// The remote identity changed (its state dir was reset): track the new machine.
		if _, err := s.recordSSHWorker(ctx, res); err != nil {
			return w.ID, "", err
		}
		s.setLaunchState(ctx, w.ID, store.LaunchStateFailed,
			fmt.Sprintf("syred on %s now runs with a different identity (%s); remove this machine", w.SSHTarget, res.WorkerID))
		// The old record is no longer started by the hub (launch, target and URL cleared).
		if _, err := s.store.EnsureWorker(ctx, store.Worker{ID: w.ID, Launch: store.LaunchManual}); err != nil {
			return w.ID, "", err
		}
		waitID = res.WorkerID
		s.setLaunchState(ctx, waitID, store.LaunchStateStarting, "")
	}
	if nw, err := s.store.GetWorker(ctx, waitID); err == nil {
		s.attach.ensure(nw)
	}
	return waitID, deferredMessage(res), nil
}

func deferredMessage(res sshutil.BootstrapResult) string {
	if !res.StartDeferred {
		return ""
	}
	return "installed; syred will start at the next Windows login of the SSH user (a logon task only runs while that user is signed in). " + install.HeadlessHint
}

// recordSSHWorker stores the machine an SSH bootstrap installed, so the hub knows it
// (offline) before it attaches and restarts it later.
func (s *Server) recordSSHWorker(ctx context.Context, res sshutil.BootstrapResult) (store.Worker, error) {
	s.forgetRemoval(ctx, res.WorkerID)
	return s.store.EnsureWorker(ctx, store.Worker{
		ID: res.WorkerID, Name: res.Name, OS: res.RemoteOS, Arch: res.RemoteArch,
		Launch: store.LaunchSSH, SSHTarget: res.Target,
	})
}

// afterSSHBootstrap records a successful bootstrap, starts attaching to the daemon and
// tracks it until it connects (or the wait times out), so the machine list shows its
// state.
func (s *Server) afterSSHBootstrap(ctx context.Context, res sshutil.BootstrapResult) {
	if !res.OK || res.WorkerID == "" {
		return
	}
	row, err := s.recordSSHWorker(ctx, res)
	if err != nil {
		s.logger.Warn("record SSH-bootstrapped worker failed", "target", res.Target, "err", err)
		return
	}
	s.markSetupCompleted(ctx)
	s.attach.ensure(row)
	if s.hub.IsWorkerConnected(row.ID) {
		s.hub.broadcastWorkerView(ctx, row.ID)
		return
	}
	release, ok := s.launch.begin(row.ID)
	if !ok {
		return
	}
	s.setLaunchState(ctx, row.ID, store.LaunchStateStarting, "")
	deferred := deferredMessage(res)
	if !s.hub.goBackground(func(hctx context.Context) {
		defer release()
		s.awaitConnect(hctx, row.ID, deferred, nil, release)
	}) {
		release()
	}
}

// StartLaunchReconciler attaches to every ssh and local machine right away. Daemons
// that are down are restarted by the attach loops (restart.go), but not before grace
// has passed: it lets running daemons attach (or reconnect) first. After grace it also
// clears launch states a previous hub run left behind.
func (s *Server) StartLaunchReconciler(grace time.Duration) {
	s.hub.restarts.holdUntil(time.Now().Add(grace))
	s.hub.goBackground(s.removalLoop)
	s.hub.goBackground(func(ctx context.Context) {
		s.startAttachers(ctx)
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.reconcileLaunches(ctx)
	})
}

// reconcileLaunches clears stale launch states: a connected machine has none, and a
// "starting" with no start running is left over from an earlier hub run.
func (s *Server) reconcileLaunches(ctx context.Context) {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		s.logger.Warn("launch reconciler: list workers failed", "err", err)
		return
	}
	for _, w := range workers {
		if w.Launch == store.LaunchManual || w.LaunchState == store.LaunchStateNone {
			continue
		}
		if s.hub.IsWorkerConnected(w.ID) || (w.LaunchState == store.LaunchStateStarting && !s.launch.starting(w.ID)) {
			s.setLaunchState(ctx, w.ID, store.LaunchStateNone, "")
		}
	}
}

// registerLaunchRoutes registers the routes that start daemons: local and hub-started machines, daemon status, setup and guests.
func (s *Server) registerLaunchRoutes() {
	s.mux.Handle("POST /api/workers/local", s.requireBrowserAuth(s.handleAddLocalWorker))
	s.mux.Handle("POST /api/workers/{id}/start", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleStartWorker)))
	s.mux.Handle("GET /api/workers/{id}/daemon", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleGetWorkerDaemon)))
	s.mux.Handle("GET /api/setup", s.requireBrowserAuth(s.handleGetSetup))
	s.mux.Handle("POST /api/setup/dismiss", s.requireBrowserAuth(s.handleDismissSetup))
	s.mux.Handle("GET /api/guests/discover", s.requireBrowserAuth(s.handleDiscoverGuests))
	s.mux.Handle("POST /api/guests/bootstrap", s.requireBrowserAuth(s.handleGuestBootstrap))
}
