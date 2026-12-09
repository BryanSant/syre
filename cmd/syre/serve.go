package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/stall"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/syrehome"
)

// pendingRestart receives the restart an update asked for, run once the hub has shut
// down.
var pendingRestart *selfupdate.Restarter

// shutdownTimeout bounds how long shutdown waits for in-flight work to drain.
const shutdownTimeout = 10 * time.Second

// launchGrace is how long after startup the hub waits for configured daemons to
// reconnect before starting the ones that did not (a variable for tests).
var launchGrace = 15 * time.Second

// runServe runs the controller until ctx is cancelled (or the listener fails), then
// shuts down in order: cancel the server-lifetime context, close hub sockets, drain
// HTTP handlers (including hijacked WebSocket handlers), wait for background
// goroutines, and only then close the store, so nothing writes into the home after
// runServe returns. update, when set, tells the hub how it runs so it can update itself
// (the serve command passes it; tests pass nil, and never share one between hubs: the
// hub writes update markers into its home). onListening, if non-nil, receives the bound
// address (used by tests listening on port 0).
func runServe(ctx context.Context, cfg config.ControllerConfig, logger *slog.Logger, update *fleetupdate.UpdateHost, onListening func(net.Addr)) (err error) {
	// Background goroutines get their own lifetime context so they are stopped
	// explicitly during shutdown, after request handlers have drained.
	lifeCtx, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()

	if err := prepareDBFile(cfg.DBPath); err != nil {
		return err
	}
	st, err := sqlite.Open(lifeCtx, cfg.DBPath)
	if err != nil {
		return err
	}
	// Deferred first, so it runs last: after every handler and goroutine is done.
	defer func() {
		if cerr := st.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close store: %w", cerr)
		}
	}()
	if err := secureDBFiles(cfg.DBPath); err != nil {
		logger.Warn("could not restrict database file permissions", "db", cfg.DBPath, "err", err)
	}

	srv, err := controller.NewServer(cfg, st, logger, version)
	if err != nil {
		return err
	}
	configureServeUpdates(srv, cfg, update)
	var bg sync.WaitGroup
	bg.Go(srv.PruneRemoteCopies) // read-only copies of other machines' files, after 7 days
	if v := os.Getenv(stall.MinuteEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			srv.Hub().StallMinute = d
		}
	}
	bg.Go(func() { srv.Hub().RunReaper(lifeCtx) })

	rawLn, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		cancelLife()
		bg.Wait()
		return err
	}
	ln := controller.NewSwapListener(rawLn)
	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return lifeCtx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()

	logger.Info("Listening on " + ln.Addr().String())
	if addr := cfg.Git.SSHListen; addr != "" {
		// Git over SSH ([git] ssh_listen; off until set).
		sshLn, err := net.Listen("tcp", addr)
		if err != nil {
			_ = httpSrv.Close() // the hub does not start half-way
			cancelLife()
			bg.Wait()
			return fmt.Errorf("git.ssh_listen %s: %w", addr, err)
		}
		bg.Go(func() {
			if err := srv.ServeGitSSH(sshLn); err != nil {
				logger.Error("git over SSH stopped", "err", err)
			}
		})
	}
	logger.Debug("controller config", "db", cfg.DBPath, "mcp_http", cfg.EnableMCPHTTP, "auth_enabled", !cfg.NoAuth)
	if cfg.SyredHome != "" {
		logger.Info("This machine's syred uses the Syre home " + cfg.SyredHome + " (syred_home / $" + syrehome.SyredHomeEnv + ")")
	}
	srv.SetListenAddr(ln.Addr().String())
	srv.SetNetworkRebinder(serveRebinder(ln, cfg, logger))
	if cfg.RecoveryKeyInTokensFile {
		path := resolveTokensFile(cfg)
		srv.SetRecoveryKeyRotator(func(k string) error { return rotateRecoveryKeyInFile(path, k) })
	}
	if !cfg.NoAuth {
		announceSignIn(lifeCtx, srv, cfg, ln.Addr().String(), logger)
	}
	// Start configured daemons (local and SSH hosts) that do not reconnect on their own.
	srv.StartLaunchReconciler(launchGrace)
	if onListening != nil {
		onListening(ln.Addr())
	}
	// Up and serving: confirm an update to its rollback watch.
	srv.UpdateStarted()

	runErr := awaitServeEnd(ctx, srv, serveErr)

	logger.Info("syre controller shutting down")
	shutdownServe(srv, httpSrv, cancelLife, logger)
	bg.Wait()
	return runErr
}

// configureServeUpdates tells srv how the hub runs, so it can update itself (update nil:
// it cannot).
func configureServeUpdates(srv *controller.Server, cfg config.ControllerConfig, update *fleetupdate.UpdateHost) {
	if update != nil {
		host := *update
		if host.DataDir == "" {
			host.DataDir = filepath.Dir(cfg.DBPath)
		}
		host.SchemaChecksum = sqlite.SchemaChecksum()
		srv.ConfigureUpdates(host)
	}
}

// serveRebinder moves the hub's listener to a new address, recording it in hub.toml and
// (with auth) in local-hub.json for the CLI.
func serveRebinder(ln *controller.SwapListener, cfg config.ControllerConfig, logger *slog.Logger) func(target string) (string, error) {
	hubCfgPath := filepath.Join(filepath.Dir(cfg.DBPath), hubConfigName)
	return func(target string) (string, error) {
		newAddr, err := ln.Rebind(target)
		if err != nil {
			return "", err
		}
		logger.Info("Rebound listener to " + newAddr.String())
		if err := setup.SetHubListenAddr(hubCfgPath, target); err != nil {
			logger.Warn("could not persist listen_addr to hub.toml", "path", hubCfgPath, "err", err)
		}
		if !cfg.NoAuth {
			if err := recordLocalHub(newAddr.String(), resolveTokensFile(cfg)); err != nil {
				logger.Debug("could not update local-hub.json after rebind", "err", err)
			}
		}
		return newAddr.String(), nil
	}
}

// awaitServeEnd waits until ctx ends, the HTTP server stops (its error, unless it was
// closed) or an update asks for a restart (kept in pendingRestart).
func awaitServeEnd(ctx context.Context, srv *controller.Server, serveErr <-chan error) error {
	var runErr error
	select {
	case <-ctx.Done():
	case e := <-serveErr:
		if e != nil && !errors.Is(e, http.ErrServerClosed) {
			runErr = e
		}
	case r := <-srv.RestartRequested():
		// A self-update swapped the binary (internal/fleetupdate): shut down, then restart on it.
		pendingRestart = r
	}
	return runErr
}

// shutdownServe shuts the hub down in order, within shutdownTimeout: the server-lifetime
// context, the hub's sockets, then the HTTP handlers.
func shutdownServe(srv *controller.Server, httpSrv *http.Server, cancelLife context.CancelFunc, logger *slog.Logger) {
	shCtx, shCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shCancel()
	// Cancel the server-lifetime context first: request contexts derive from it
	// (BaseContext), so long-polls and socket loops unwind, and the reaper stops.
	cancelLife()
	// Close worker/browser sockets and MCP sessions so their handlers return.
	srv.Close()
	if err := httpSrv.Shutdown(shCtx); err != nil {
		logger.Warn("http shutdown did not complete", "err", err)
	}
	if err := srv.WaitIdle(shCtx); err != nil {
		logger.Warn("request handlers still running at shutdown deadline", "err", err)
	}
}

// noteHubRefusal makes a hub that refuses its database (made by a different Syre build)
// visible where the user looks: the refusal goes into the home's run directory, where
// `syre open`, `syre setup` and `syre status` read it, and into the hub's log file (the
// command's error goes to stderr, which a hub with a log file has nowhere to show). The
// refusal is terminal (internal/running's refused.go): syre exits with
// running.ExitRefused, and a hub run by launchd unloads its own job
// (install.EndRefusedService). It returns err, as syre's exit status.
func noteHubRefusal(hp *hubProcess, dbPath string, logger *slog.Logger, logToFile bool, err error) error {
	if !errors.Is(err, sqlite.ErrIncompatibleSchema) {
		if err != nil && logToFile {
			// A hub with a log file has no terminal: its stderr goes nowhere (a port
			// another process still holds, say), so its log says why it exits.
			logger.Error("syre serve exits", "err", err)
		}
		return err
	}
	if logToFile {
		logger.Error("the hub refused its database; its logon service does not start it again until the database or the syre binary changes", "err", err)
	}
	if hp != nil {
		r := running.Refused{Cause: running.RefusedSchema, Reason: err.Error(), Key: sqlite.SchemaChecksum(), Data: dbPath}
		if merr := running.MarkRefused(hp.home, running.KindHub, "", r); merr != nil {
			logger.Warn("could not record the refusal for syre open and syre setup", "err", merr)
		}
		if serr := install.EndRefusedService(hp.rec.Service); serr != nil {
			logger.Warn("could not unload the hub's LaunchAgent; launchd starts it again", "err", serr)
		}
	}
	return exitStatus{code: running.ExitRefused, err: err}
}

// declineRefusedHub is the start of a hub its logon service started while this home's
// refusal still stands: the same build (schema) refused the same database file, which
// is unchanged. It exits at once with running.ExitRefused, without opening the database,
// writing the log or touching the refusal, so the Windows task's every-minute keep-alive
// costs nothing; under systemd that status ends the restarts, and under launchd the job
// unloads itself. A different build or another database file starts normally.
func declineRefusedHub(home, dbPath string, svc *running.Service) error {
	if _, ok := running.RefusalStands(home, running.KindHub, "", sqlite.SchemaChecksum(), dbPath); !ok {
		return nil
	}
	_ = install.EndRefusedService(svc)
	return exitStatus{code: running.ExitRefused}
}

// hubRefusal is the reason this home's hub refused to start, when it did at or after
// since, or when the refusal still stands for this build (declineRefusedHub: a hub its
// service starts now declines without writing anything); "" otherwise. A zero since
// takes any refusal.
func hubRefusal(home string, since time.Time) string {
	r, ok := running.ReadRefused(home, running.KindHub, "")
	if !ok || (r.At.Before(since) && !(r.Key == sqlite.SchemaChecksum() && r.DataUnchanged())) {
		return ""
	}
	return r.Reason
}

// signInQROut receives the startup sign-in QR code when it is a terminal (a variable
// for tests).
var signInQROut io.Writer = os.Stderr

// announceSignIn mints a pairing code at startup and prints one short line with its
// link (plus a QR code in a terminal), so the first browser or phone signs in by
// opening the link: nobody copies a token.
func announceSignIn(ctx context.Context, srv *controller.Server, cfg config.ControllerConfig, listenAddr string, logger *slog.Logger) {
	base, loopbackOnly := controller.BestBaseURL(listenAddr, cfg.PublicURL)
	pc, err := srv.MintPairingCode(ctx, base, "hub startup", "")
	if err != nil {
		logger.Warn("could not create a sign-in link; run syre pair", "err", err)
		return
	}
	note := "10 min"
	if loopbackOnly {
		note = "10 min, loopback"
	}
	logger.Info(fmt.Sprintf("Sign in: %s (%s)", pc.URL, note))
	writeQR(signInQROut, pc.URL)
}

// writeSyredRefusals says why this machine's syred does not run, when it refused to
// (running.Refused: the hub requires a credential it has none of, or its config is
// invalid) and still does: its homes are syred's own (StateDir) and the one a hub on
// this machine runs it in ($SYRED_HOME).
func writeSyredRefusals(w io.Writer) {
	seen := map[string]bool{}
	for _, home := range []string{syrehome.StateDir(), syrehome.SyredStateDir(os.Getenv(syrehome.SyredHomeEnv))} {
		if home == "" || seen[home] {
			continue
		}
		seen[home] = true
		for _, r := range running.ListRefused(home, running.KindSyred) {
			if r.Data != "" && !r.DataUnchanged() {
				continue // its input changed: the next start decides again
			}
			what := "this machine's syred"
			if r.Instance != "" {
				what += " " + r.Instance
			}
			fmt.Fprintf(w, "\n%s does not run: it refused to start at %s: %s\n  %s\n", what, r.At.Local().Format(time.RFC3339), r.Reason, r.Remedy())
		}
	}
}
