package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/logx"
	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/transferkey"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/BryanSant/syre/internal/worker/drivers"
	"github.com/BryanSant/syre/internal/worker/guard"
	"github.com/BryanSant/syre/internal/worker/shellenv"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var version = "dev"

func main() {
	if err := newRootCmd().Execute(); err != nil {
		var ec exitCodeError
		if errors.As(err, &ec) {
			// The elevated child already printed its error, relayed to this terminal.
			os.Exit(ec.code)
		}
		var refusal running.Refusal
		if errors.As(err, &refusal) {
			// Cannot run until the user acts: its service does not restart it.
			if refusal.Err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", "syred", err)
			}
			os.Exit(running.ExitRefused)
		}
		fmt.Fprintf(os.Stderr, "%s: %v\n", "syred", err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var home string
	rootCmd := &cobra.Command{
		// Runtime errors are printed once, by main, without the usage text.
		SilenceUsage:  true,
		SilenceErrors: true,
		Use:           "syred",
		Short:         "Syre cross-platform worker daemon",
		Version:       version,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return setupHome(cmd, home)
		},
	}
	rootCmd.PersistentFlags().StringVar(&home, "home", "", "Syre home: syred's state and config (default ~/.syre, or $"+syrehome.Env+")")

	rootCmd.AddCommand(newRunCmd(), newIDCmd())
	rootCmd.AddCommand(newDoctorCmd())
	rootCmd.AddCommand(newInstallHooksCmd())
	rootCmd.AddCommand(newHookEventCmd())
	rootCmd.AddCommand(newDaemonMCPCmd())
	rootCmd.AddCommand(newMCPBridgeCmd())
	rootCmd.AddCommand(newJoinCmd(), newInstallCmd(), newUninstallCmd(), newStatusCmd(), newStopCmd(), newStartDetachedCmd())
	rootCmd.AddCommand(newAttachCmd(), newHubKeyCmd(), newTransferKeyCmd(), newReceiveCmd())
	rootCmd.AddCommand(newElevatedChildCmd(), newGitCredentialCmd())
	rootCmd.AddCommand(selfupdate.NewRestartAfterCmd(), newTrayCmd(), newTrayStatusCmd(), newExecHostCmd())
	return rootCmd
}

// setupHome applies --home and makes relative home overrides absolute, logging to
// stderr.
func setupHome(cmd *cobra.Command, home string) error {
	errw := cmd.ErrOrStderr()
	for _, n := range syrehome.NormalizeEnv() {
		fmt.Fprintf(errw, "syred: %s\n", n)
	}
	if cmd.Flags().Changed("home") {
		abs, rel, err := syrehome.Set(home)
		if err != nil {
			return err
		}
		if rel {
			fmt.Fprintf(errw, "syred: --home %s is relative; using %s\n", home, abs)
		}
	}
	return nil
}

// runOptions are the `run` flags. `install` and `id` accept the same set, so the config
// they resolve is exactly the one `run` would use.
type runOptions struct {
	configPath       string
	controllerURL    string
	workerID         string
	name             string
	hostGroup        string
	isolation        string
	sandbox          bool
	sandboxShell     bool
	allowedRoots     []string
	checkoutRoots    []string
	tags             []string
	enableMockDriver bool
	guardrails       string
	logFile          string
}

func (o *runOptions) bind(fs *pflag.FlagSet) {
	fs.StringVarP(&o.configPath, "config", "c", "", "Path to worker TOML config file")
	fs.StringVar(&o.controllerURL, "controller", "", "Hub WebSocket URL to connect out to (joined machines); empty: serve the hub on the local socket")
	fs.StringVar(&o.workerID, "id", "", "Stable worker id, a UUID (defaults to the persisted identity in ~/.syre/worker-id-<name>-<isolation>)")
	fs.StringVar(&o.name, "name", "", "Worker display name (defaults to hostname)")
	fs.StringVar(&o.hostGroup, "host-group", "", "Physical host group name (defaults to name)")
	fs.StringVar(&o.isolation, "isolation", "", "Isolation tier: host, container, or vm")
	fs.BoolVar(&o.sandbox, "sandbox", false, "Opt-in sandboxed mode (disables YOLO/skip-permissions flags)")
	fs.BoolVar(&o.sandboxShell, "sandbox-allow-shell", false, "With --sandbox, still accept the unrestricted shell driver (env SYRED_SANDBOX_ALLOW_SHELL=1)")
	fs.StringSliceVar(&o.allowedRoots, "allowed-roots", nil, "Opt-in comma-separated list of allowed workdir roots")
	fs.StringSliceVar(&o.checkoutRoots, "checkout-roots", nil, "Directories to scan for git checkouts (default: allowed roots plus ~/src)")
	fs.StringSliceVar(&o.tags, "tag", nil, "Worker tags in key=value format (repeatable)")
	fs.BoolVar(&o.enableMockDriver, "enable-mock-driver", false, "Expose the built-in deterministic mock driver")
	fs.StringVar(&o.guardrails, "guardrails", "", "Guardrail mode: auto (default: from the environment), passthrough, adaptive or adaptive_strict")
	fs.StringVar(&o.logFile, "log-file", "", "Append logs to this file instead of stderr (used by the Windows logon task and service)")
}

// resolve loads the config file and overlays every explicitly set flag, then validates.
func (o *runOptions) resolve(fs *pflag.FlagSet) (config.WorkerConfig, error) {
	o.configPath = absFlagPath(o.configPath, "--config")
	o.logFile = absFlagPath(o.logFile, "--log-file")
	cfg, err := config.LoadWorkerConfig(o.configPath)
	if err != nil {
		return cfg, err
	}
	if fs.Changed("controller") {
		cfg.ControllerURL = o.controllerURL
	}
	if fs.Changed("id") {
		cfg.WorkerID = o.workerID
	}
	if fs.Changed("name") {
		cfg.Name = o.name
	}
	if fs.Changed("host-group") {
		cfg.HostGroup = o.hostGroup
	}
	if fs.Changed("isolation") {
		cfg.Isolation = o.isolation
	}
	if fs.Changed("sandbox") {
		cfg.Sandbox = o.sandbox
	}
	if fs.Changed("allowed-roots") {
		cfg.AllowedRoots = o.allowedRoots
	}
	if fs.Changed("checkout-roots") {
		cfg.CheckoutRoots = o.checkoutRoots
	}
	if fs.Changed("enable-mock-driver") {
		cfg.EnableMockDriver = o.enableMockDriver
	}
	if fs.Changed("guardrails") {
		cfg.Guardrails = o.guardrails
	}
	if _, err := guard.ParseMode(cfg.Guardrails); err != nil {
		return cfg, err
	}
	for _, kv := range o.tags {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.TrimSpace(k) != "" {
			cfg.Tags[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if err := cfg.Validate(); err != nil {
		return cfg, fmt.Errorf("invalid worker config: %w", err)
	}
	return cfg, nil
}

// absFlagPath makes a path flag absolute once, at startup.
func absFlagPath(p, flag string) string {
	if p == "" {
		return p
	}
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			fmt.Fprintf(os.Stderr, "syred: %s %s is relative; using %s\n", flag, p, abs)
			p = abs
		}
	}
	return p
}

func newRunCmd() *cobra.Command {
	var o runOptions
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start the syred worker daemon",
		Long: `Start the syred worker daemon.

Without --controller (machines the hub added itself, locally or over SSH), syred
serves the hub on its local socket, /tmp/syre-<uid>/<key>.sock
(%LOCALAPPDATA%\Syre\run\<key>.sock on Windows; the key hashes the Syre home and the
worker id), and the hub attaches to it: directly on the hub's machine, over SSH
(syred attach) elsewhere.
With --controller (machines joined with a code), it connects out to the hub with its
machine credential.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, cfgErr := o.resolve(cmd.Flags())
			var known *config.WorkerConfig
			if cfgErr == nil {
				known = &cfg
			}
			id := identify(o.configPath, known)
			// A start by its service while a refusal stands: exit at once, writing nothing.
			if err := declineRefused(id, o.configPath, known); err != nil {
				return err
			}
			err := withRunLog(&o, func(logger *slog.Logger) error {
				if cfgErr != nil {
					return refuseConfig(id, o.configPath, cfgErr, logger)
				}
				return runWorker(cmd, &o, cfg, logger)
			})
			recordExit(id, o.logFile, err)
			return err
		},
	}
	o.bind(cmd.Flags())
	return cmd
}

// runIdentity is which syred a `syred run` is: its Syre home, its instance, and the
// logon service that started it (nil: started by hand).
type runIdentity struct {
	home     string
	instance string
	// known: the instance is known (an installed config, or a valid one naming it), so
	// its refusals can be recorded and read.
	known bool
	svc   *running.Service
}

// identify works out a run's identity: the instance whose installed config configPath
// is (syred.toml, syred-<instance>.toml), else the one cfg's worker name maps to (cfg
// is nil when the config is invalid).
func identify(configPath string, cfg *config.WorkerConfig) runIdentity {
	id := runIdentity{home: syrehome.StateDir()}
	if configPath != "" {
		id.instance, id.known = install.InstanceOfConfig(filepath.Base(configPath))
	}
	if !id.known && cfg != nil {
		if host, herr := os.Hostname(); herr == nil {
			id.instance = install.InstanceFor(cfg.Name, host)
		}
		id.known = true
	}
	id.svc = running.DetectService(func(m string) string { return install.ServiceNameOf(running.KindSyred, m, id.instance) })
	return id
}

// credentialPath is where the machine credential of cfg's identity is kept.
func credentialPath(cfg config.WorkerConfig) string {
	return worker.CredentialPath("", worker.WorkerIDFor(cfg))
}

// declineRefused is the start of a syred its logon service started while its recorded
// refusal still stands (running.Refused): the same config file, unchanged, that this
// version refused; or, for the same hub, still no credential file (the same one as when
// it was refused). It exits at once with running.ExitRefused, without opening the log or
// touching the refusal, so the Windows task's every-minute keep-alive costs nothing; under
// systemd that status ends the restarts, and under launchd the job unloads itself. Once
// the input changes (the config was edited, `syred join` saved a credential), it starts
// normally. A syred started by hand always tries.
func declineRefused(id runIdentity, configPath string, cfg *config.WorkerConfig) error {
	if id.svc == nil || !id.known {
		return nil
	}
	r, ok := running.ReadRefused(id.home, running.KindSyred, id.instance)
	if !ok {
		return nil
	}
	stands := false
	switch r.Cause {
	case running.RefusedConfig:
		stands = configPath != "" && r.Stands(version, configPath)
	case running.RefusedNoCredential:
		stands = cfg != nil && cfg.Credential == "" && cfg.ControllerURL != "" && r.Stands(cfg.ControllerURL, credentialPath(*cfg))
	}
	if !stands {
		return nil
	}
	_ = install.EndRefusedService(id.svc)
	return refusalExit(id.svc, running.Refusal{})
}

// refusalExit ends a refusing syred with err (a running.Refusal). A Windows service must
// still report to the service control manager, as a clean stop, or it would count as a
// failure its recovery actions restart; everything else just exits.
func refusalExit(svc *running.Service, err error) error {
	if svc != nil && svc.Mechanism == running.WinSvc {
		return runDaemon(func(context.Context) error { return err })
	}
	return err
}

// terminalConfigError reports whether a config error cannot go away without the user
// changing the config: anything but a failure to read an existing file.
func terminalConfigError(err error) bool {
	var pe *fs.PathError
	return !errors.As(err, &pe) || errors.Is(err, fs.ErrNotExist)
}

// refuseConfig ends a syred whose config is invalid. The refusal is terminal: it is
// recorded in the home with the config file's stamp (declineRefused), and syred exits
// with running.ExitRefused, so its service does not start it again until the file
// changes.
func refuseConfig(id runIdentity, configPath string, err error, logger *slog.Logger) error {
	if !terminalConfigError(err) {
		return err
	}
	r := running.Refused{Cause: running.RefusedConfig, Reason: err.Error(), Key: version, Data: configPath}
	return refusalExit(id.svc, refuse(id, r, err, logger))
}

// refuse records r for id (when its instance is known), keeps its service from starting
// it again, and returns the refusal syred exits with (a running.Refusal; outside the
// daemon's own run under the service control manager, the caller passes it through
// refusalExit).
func refuse(id runIdentity, r running.Refused, err error, logger *slog.Logger) error {
	if id.known && id.home != "" {
		if merr := running.MarkRefused(id.home, running.KindSyred, id.instance, r); merr != nil {
			logger.Warn("could not record the refusal for syred status", "err", merr)
		}
	}
	if serr := install.EndRefusedService(id.svc); serr != nil {
		logger.Warn("could not unload syred's LaunchAgent; launchd starts it again", "err", serr)
	}
	r.Instance = id.instance
	what := "until the user acts"
	if r.Data != "" {
		what = "until " + r.Data + " changes"
	}
	return running.Refusal{Err: fmt.Errorf("%w; its logon service does not start syred again %s: %s", err, what, r.Remedy())}
}

// recordExit records why a run of id ended with err in its home (running.Exited), for
// whoever waits for it to come up: `syred status`, `syre setup`, the hub that started
// it. A refusal has its own record (running.Refused); a clean stop records nothing.
func recordExit(id runIdentity, logFile string, err error) {
	if err == nil || running.IsRefusal(err) || !id.known || id.home == "" {
		return
	}
	_ = running.MarkExited(id.home, running.KindSyred, id.instance, running.Exited{
		PID: os.Getpid(), Code: 1, Reason: err.Error(), Log: logFile,
	})
}

// withRunLog opens the daemon's log (--log-file, else stderr) before anything else and
// runs fn with a logger on it. Under a logon task or a service stderr goes nowhere
// anyone sees, so an error fn returns is logged there too (main prints it to stderr),
// and so is a crash: a panic in any goroutine or a fatal runtime error.
func withRunLog(o *runOptions, fn func(*slog.Logger) error) error {
	o.logFile = absFlagPath(o.logFile, "--log-file")
	if o.logFile == "" {
		return fn(logx.New(os.Stderr, slog.LevelInfo))
	}
	f, err := openLogFile(o.logFile)
	if err != nil {
		return fmt.Errorf("open --log-file: %w", err)
	}
	defer func() { _ = f.Close() }()
	logger := logx.New(f, slog.LevelInfo)
	if err := fn(logger); err != nil {
		logger.Error("syred exits: " + err.Error())
		return err
	}
	return nil
}

// runWorker runs the daemon with cfg until it stops. It logs why it stops, except for
// an error, which it returns.
func runWorker(cmd *cobra.Command, o *runOptions, cfg config.WorkerConfig, logger *slog.Logger) error {
	id := identify(o.configPath, &cfg)
	home, instance, svc := id.home, id.instance, id.svc
	if svc != nil {
		// A Windows task's keep-alive after `syred stop` (every minute): exit at once.
		if stop, why := running.SuppressedByStop(home, running.KindSyred); stop {
			logger.Info("not starting: syred was " + why)
			return nil
		}
	}
	// It runs now: an earlier refusal no longer applies (it records a new one if it
	// refuses again).
	running.ClearRefused(home, running.KindSyred, instance)
	if to := syrehome.LeaveHome(home); to != "" {
		logger.Info("working directory moved out of the Syre home, to " + to)
	}
	shellenv.SetDisabled(!cfg.ShouldInheritShellEnv())
	if cfg.ShouldInheritShellEnv() {
		st := shellenv.Default().Refresh(cmd.Context())
		if st.Err != "" {
			logger.Warn("shellenv: capture failed; falling back to daemon environment", "source", st.Source, "err", st.Err)
		} else {
			logger.Info("shellenv", "source", st.Source, "vars", st.Vars, "duration_ms", st.Duration.Milliseconds())
		}
	} else {
		logger.Info("shellenv", "source", "disabled")
	}
	if cfg.ControllerURL != "" && cfg.Credential == "" {
		cfg.Credential, _ = worker.LoadCredential("", worker.WorkerIDFor(cfg))
		if cfg.Credential == "" {
			logger.Warn("no machine credential; only a --no-auth hub accepts this")
		}
	}
	// Clones of the hub's hosted repos ask this syred for its credential.
	if exe, err := os.Executable(); err == nil {
		cfg.GitCredentialHelper = gitCredentialHelper(exe, home, worker.WorkerIDFor(cfg))
	}
	// Temporary files go in a directory of this run's own, under one only this identity
	// uses; what earlier runs left there (killed, crashed, stopped mid-probe) goes first.
	if state := cmp.Or(strings.TrimSpace(cfg.StateDir), home); state != "" {
		n, serr := scratch.Own(filepath.Join(state, "tmp", worker.WorkerIDFor(cfg)))
		if serr != nil {
			logger.Warn("temporary files: "+serr.Error(), "dir", scratch.Dir())
		}
		if n > 0 {
			logger.Info("removed the temporary files of earlier runs", "runs", n)
		}
		defer func() { _ = scratch.Release() }()
	}
	daemon := worker.NewDaemon(cfg, drivers.DefaultRegistry, logger)
	gcfg, err := worker.MachineGuardConfig(cmd.Context(), cfg.Guardrails, logger)
	if err != nil {
		return err
	}
	g := guard.New(gcfg)
	daemon.SetGuard(g)
	{
		st := g.Status()
		logger.Info("guardrails", "mode", st.Mode, "source", st.ModeSource, "mechanism", st.Mechanism,
			"reserve_mb", st.Reserve>>20, "total_mb", st.TotalRAM>>20, "desktop", st.Desktop)
		for _, n := range st.ProtectNotes {
			logger.Info("guardrails: " + n)
		}
	}
	sandboxShell := o.sandboxShell
	if !cmd.Flags().Changed("sandbox-allow-shell") {
		sandboxShell = envBool("SYRED_SANDBOX_ALLOW_SHELL")
	}
	if cfg.Sandbox && sandboxShell {
		logger.Warn("sandboxed worker opted in to the unrestricted shell driver (--sandbox-allow-shell)")
	}
	daemon.SetAllowSandboxShell(sandboxShell)
	daemon.SetVersion(version)
	daemon.SetRestartContext(worker.RestartContext{Home: home, Service: svc})
	if exe, xerr := selfupdate.Executable(); xerr == nil {
		atomicfile.SweepAside(exe) // what an update or setup on Windows moved aside
		// The menu bar / tray icon for this home (SYR-RREKJ), unless one runs already.
		tray.Launch(home, exe, svc)
	}

	// Record the process in its home, so `syred stop` and `syre stop --all` find it
	// (SYR-9K2MB), and stop when one asks (on Windows, with a stop request file).
	running.ClearStopped(home, running.KindSyred)
	if home != "" {
		rec := running.Self(running.KindSyred, home, svc)
		rec.Instance = instance
		if remove, werr := running.Write(rec); werr == nil {
			defer remove()
			// It runs: an earlier error exit is history (it records a new one if it ends
			// with an error again).
			running.ClearExited(home, running.KindSyred, instance)
		} else {
			logger.Warn("could not record the syred process; syred stop will not find it", "err", werr)
		}
	}
	var stopCause error
	err = runDaemon(func(ctx context.Context) error {
		if home != "" {
			var cancel context.CancelFunc
			ctx, cancel = running.StopRequested(ctx, home, running.KindSyred, time.Second)
			defer cancel()
		}
		err := daemon.Run(ctx)
		stopCause = context.Cause(ctx)
		if errors.Is(err, worker.ErrCredentialRequired) {
			// The hub requires a credential and none is saved: no restart changes that
			// until `syred join` saves one (or the config names another hub).
			r := running.Refused{Cause: running.RefusedNoCredential, Reason: err.Error(), Key: cfg.ControllerURL, Data: credentialPath(cfg)}
			return refuse(id, r, err, logger)
		}
		return err
	})
	if r := daemon.PendingRestart(); r != nil {
		// A self-update swapped the binary (SYR-8S8HF): restart on it. Under launchd or
		// systemd exiting is enough; otherwise a helper or an exec starts the new one.
		logger.Info("restarting on the updated syred")
		if _, rerr := r.Prepare(); rerr != nil {
			return fmt.Errorf("could not restart on the updated syred; start it again by hand: %w", rerr)
		}
		return nil
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	logger.Info(stopLine(stopCause))
	return nil
}

// stopLine is the last line a daemon that stops without an error logs: what stopped
// it (a signal, its service, a stop request, its task's console host ending), else
// that it ended by itself (removed from the fleet).
func stopLine(cause error) string {
	if cause == nil || errors.Is(cause, context.Canceled) {
		return "syred stopped"
	}
	return "syred stopped: " + cause.Error()
}

// newIDCmd prints the worker identity (the hub's workers.id) that `syred run` with the
// same flags/config would register with, creating the persisted identity if absent.
func newIDCmd() *cobra.Command {
	var o runOptions
	cmd := &cobra.Command{
		Use:   "id [run flags]",
		Short: "Print the worker id `syred run` with the same flags would use (creating it if needed)",
		Long: `Print the persistent worker identity (a UUIDv7, the hub's workers.id) that
` + "`syred run`" + ` with the same --config/--name/--isolation would connect with. The identity
file is created if it does not exist yet, so the daemon started afterwards uses the same
id. The hub runs this (locally or over SSH) to know a host before its daemon connects.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := o.resolve(cmd.Flags())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), worker.WorkerIDFor(cfg))
			return nil
		},
	}
	o.bind(cmd.Flags())
	_ = cmd.Flags().MarkHidden("log-file")
	return cmd
}

// newTransferKeyCmd prints (and with --rotate replaces) this daemon's transfer-channel
// public key (SYR-DRQAZ). The private key stays in the state directory.
func newTransferKeyCmd() *cobra.Command {
	var o runOptions
	var rotate bool
	cmd := &cobra.Command{
		Use:   "transfer-key [run flags]",
		Short: "Print this daemon's transfer public key and fingerprint (--rotate makes a new pair)",
		Long: `Print the ed25519 public key this daemon uses to send data directly to other
machines, and its SHA256 fingerprint. The private key never leaves this machine. With
--rotate a new pair replaces it; syred registers the new key with the hub when it next
connects (restart syred to do that now), and the hub revokes grants for the old key.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := o.resolve(cmd.Flags())
			if err != nil {
				return err
			}
			pub, err := worker.TransferKeyFor(cfg, rotate)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), pub)
			fmt.Fprintln(cmd.OutOrStdout(), transferkey.Fingerprint(pub))
			return nil
		},
	}
	o.bind(cmd.Flags())
	_ = cmd.Flags().MarkHidden("log-file")
	cmd.Flags().BoolVar(&rotate, "rotate", false, "Replace the key pair with a new one")
	return cmd
}

// envBool reports whether the named environment variable is set to a truthy value.
func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func newDoctorCmd() *cobra.Command {
	var (
		configPath       string
		controllerURL    string
		sandbox          bool
		enableMockDriver bool
	)

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Verify installed agent CLIs, git availability, PTY support, and controller connectivity",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWorkerConfig(configPath)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("controller") {
				cfg.ControllerURL = controllerURL
			}
			if cmd.Flags().Changed("sandbox") {
				cfg.Sandbox = sandbox
			}
			if cmd.Flags().Changed("enable-mock-driver") {
				cfg.EnableMockDriver = enableMockDriver
			}

			permMode := protocol.PermissionFullAccess
			if cfg.Sandbox {
				permMode = protocol.PermissionSandboxed
			}

			printDoctorPosture(cmd.Context(), cfg, permMode)
			printDoctorDrivers(cfg)

			fmt.Println("\nSystem Checks:")
			if gitPath, err := exec.LookPath("git"); err == nil {
				fmt.Printf("  [OK] git      -> %s\n", gitPath)
			} else {
				fmt.Printf("  [!!] git      -> not found (checkout isolation unavailable)\n")
			}
			checkDoctorPTY(permMode)
			checkDoctorHub(cfg)
			return nil
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "Path to worker TOML config file")
	cmd.Flags().StringVar(&controllerURL, "controller", "", "Hub WebSocket URL to check (default: the config's; empty: local socket)")
	cmd.Flags().BoolVar(&sandbox, "sandbox", false, "Check with sandboxed permission posture")
	cmd.Flags().BoolVar(&enableMockDriver, "enable-mock-driver", false, "Include mock driver in output")
	return cmd
}

// printDoctorPosture prints the machine's isolation, permissions, roots, guardrails and
// shell environment.
func printDoctorPosture(ctx context.Context, cfg config.WorkerConfig, permMode protocol.PermissionMode) {
	fmt.Printf("syred doctor (%s/%s)\n", runtime.GOOS, runtime.GOARCH)
	fmt.Printf("  Isolation Tier   : %s\n", cfg.Isolation)
	fmt.Printf("  Permission Mode  : %s\n", permMode)
	if len(cfg.AllowedRoots) > 0 {
		fmt.Printf("  Allowed Roots    : %s\n", strings.Join(cfg.AllowedRoots, ", "))
	} else {
		fmt.Printf("  Allowed Roots    : (unrestricted)\n")
	}
	if len(cfg.CheckoutRoots) > 0 {
		fmt.Printf("  Checkout Roots   : %s\n", strings.Join(cfg.CheckoutRoots, ", "))
	}

	if gcfg, gerr := worker.MachineGuardConfig(ctx, cfg.Guardrails, nil); gerr != nil {
		fmt.Printf("  Guardrails       : invalid: %v\n", gerr)
	} else {
		st := guard.Describe(gcfg)
		fmt.Printf("  Guardrails       : %s (%s), %s\n", st.Mode, st.ModeSource, st.Mechanism)
		fmt.Printf("  Survival Reserve : %d MiB of %d MiB (%s)\n", st.Reserve>>20, st.TotalRAM>>20, map[bool]string{true: "desktop", false: "headless"}[st.Desktop])
	}
	{
		r := shellenv.New(shellenv.Options{Disabled: !cfg.ShouldInheritShellEnv()})
		st := r.Refresh(ctx)
		switch {
		case !st.Enabled:
			fmt.Printf("  Shell Env        : disabled (inherit_shell_env = false)\n")
		case st.Err != "":
			fmt.Printf("  Shell Env        : fallback (%s): %s\n", st.Source, st.Err)
		default:
			fmt.Printf("  Shell Env        : %s (%d vars, %s)\n", st.Source, st.Vars, st.Duration.Round(time.Millisecond))
		}
	}
}

// printDoctorDrivers prints each agent driver and where its CLI is found.
func printDoctorDrivers(cfg config.WorkerConfig) {
	fmt.Println("\nAgent Drivers:")
	for _, d := range drivers.DefaultRegistry.All() {
		if d.Name() == "mock" && !cfg.EnableMockDriver {
			continue
		}
		if p, ok := d.Detect(); ok {
			fmt.Printf("  [OK] %-12s -> %s\n", d.Name(), p)
		} else {
			fmt.Printf("  [--] %-12s -> not found in PATH\n", d.Name())
		}
	}
}

// checkDoctorPTY verifies PTY allocation works by running the mock driver in one.
func checkDoctorPTY(permMode protocol.PermissionMode) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mockDrv, _ := drivers.DefaultRegistry.Get("mock")
	spec := mockDrv.BuildCommand(drivers.LaunchOptions{Prompt: "doctor-check", PermissionMode: permMode})
	proc, ptyErr := worker.StartPty(ctx, worker.PtyStartOptions{
		Binary: spec.Binary,
		Args:   spec.Args,
		Cols:   80,
		Rows:   24,
	})
	if ptyErr != nil {
		fmt.Printf("  [!!] pty      -> failed: %v\n", ptyErr)
		return
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		buf := make([]byte, 4096)
		for {
			if _, err := proc.Read(buf); err != nil {
				return
			}
		}
	}()
	_, _ = proc.Wait()
	_ = proc.Close()
	select {
	case <-drainDone:
	case <-time.After(500 * time.Millisecond):
	}
	fmt.Printf("  [OK] pty      -> native PTY allocation succeeded\n")
}

// checkDoctorHub checks the hub: the local socket the hub attaches to, else the
// configured hub's health endpoint.
func checkDoctorHub(cfg config.WorkerConfig) {
	// Optional controller health check.
	if cfg.ControllerURL == "" {
		fmt.Printf("  [OK] hub      -> local socket %s (the hub attaches)\n", worker.LocalSocketPath("", worker.WorkerIDFor(cfg)))
		return
	}
	healthURL := strings.Replace(cfg.ControllerURL, "ws://", "http://", 1)
	healthURL = strings.Replace(healthURL, "wss://", "https://", 1)
	healthURL = strings.TrimSuffix(healthURL, "/ws/worker") + "/api/health"
	client := &http.Client{Timeout: 3 * time.Second}
	resp, httpErr := client.Get(healthURL)
	if httpErr != nil {
		fmt.Printf("  [--] hub      -> %s unreachable (%v)\n", healthURL, httpErr)
	} else {
		_ = resp.Body.Close()
		fmt.Printf("  [OK] hub      -> %s (HTTP %d)\n", healthURL, resp.StatusCode)
	}
}

func newInstallHooksCmd() *cobra.Command {
	var remove bool
	cmd := &cobra.Command{
		Use:   "install-hooks",
		Short: "Idempotently install Syre telemetry hooks and skills for local coding agents",
		Long: `Install Syre's telemetry hooks for local coding agents: entries in
~/.claude/settings.json (edited in place, keeping the file's own formatting, after a
backup to settings.json.syre-bak-<time>; the last 3 are kept), an Antigravity skill
and a notify shim. Nothing changes when they are already installed. --remove takes them
out again and leaves the rest of the settings as they were.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			if remove {
				rep, err := worker.RemoveAgentHooks("")
				if err != nil {
					return err
				}
				if len(rep.Notes) == 0 {
					fmt.Println("No Syre hooks were installed.")
				}
				for _, n := range rep.Notes {
					fmt.Println("Syre hooks: " + n)
				}
				return nil
			}
			exe, _ := os.Executable()
			if exe == "" {
				exe = "syred"
			}
			rep, err := worker.InstallAgentHooks("", exe)
			if err != nil {
				return err
			}
			fmt.Printf("Syre hooks installed:\n")
			fmt.Printf("  Claude Code hooks : %v\n", rep.ClaudeHooksInstalled)
			fmt.Printf("  Antigravity skill : %v\n", rep.AgySkillInstalled)
			fmt.Printf("  Notify shim       : %s\n", rep.NotifyScriptPath)
			fmt.Printf("  Events inbox      : %s\n", rep.EventsFilePath)
			for _, n := range rep.Notes {
				fmt.Printf("  Note              : %s\n", n)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&remove, "remove", false, "Remove the Syre hooks instead (the rest of ~/.claude/settings.json is kept as it is)")
	return cmd
}

func newHookEventCmd() *cobra.Command {
	var (
		agent     string
		event     string
		sessionID string
		cwd       string
		filePath  string
		model     string
		message   string
	)
	cmd := &cobra.Command{
		Use:   "hook-event",
		Short: "Record a lightweight agent hook telemetry event for syred",
		RunE: func(_ *cobra.Command, _ []string) error {
			if strings.TrimSpace(agent) == "" {
				agent = "claude"
			}
			if strings.TrimSpace(event) == "" {
				event = "working"
			}
			ev := worker.HookEvent{
				SessionID: sessionID,
				Agent:     agent,
				Event:     event,
				Cwd:       cwd,
				FilePath:  filePath,
				Model:     model,
				Message:   message,
			}
			// Claude Code (and compatible agents) pass the session, cwd and tool on stdin.
			worker.ReadHookStdin(&ev)
			return worker.RecordHookEvent("", ev)
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "claude", "Agent name (claude, agy, codex, grok, copilot, muse, opencode, kiro, pi)")
	cmd.Flags().StringVar(&event, "event", "working", "Hook event name or status")
	cmd.Flags().StringVar(&sessionID, "session-id", "", "External session identifier")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Working directory (defaults to current directory)")
	cmd.Flags().StringVar(&filePath, "file", "", "Optional modified file path")
	cmd.Flags().StringVar(&model, "model", "", "Optional model name")
	cmd.Flags().StringVar(&message, "message", "", "Optional short milestone message")
	return cmd
}

func daemonMCPBridgeConfig(base, tok, mode, actor string) (mcpbridge.Config, error) {
	headers := map[string]string{
		"X-Syre-Client": "mcp",
	}
	if tok != "" {
		headers["Authorization"] = "Bearer " + tok
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "fleet":
		return mcpbridge.Config{
			URL:     strings.TrimRight(base, "/") + "/mcp",
			Headers: headers,
		}, nil
	case "issues":
		if act := strings.TrimSpace(actor); act != "" {
			headers["X-Syre-Actor"] = act
		}
		return mcpbridge.Config{
			URL:     strings.TrimRight(base, "/") + "/mcp/issues",
			Headers: headers,
		}, nil
	default:
		return mcpbridge.Config{}, fmt.Errorf("unknown --mode %q (expected fleet or issues)", mode)
	}
}

func newDaemonMCPCmd() *cobra.Command {
	var (
		configPath    string
		controllerURL string
		token         string
		mode          string
		actor         string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run a local stdio MCP server bridge for coding agents on this machine to cooperate with Syre",
		Long: `Run a local stdio MCP server bridge for coding agents on this machine to cooperate with Syre.

Modes:
  --mode fleet    (default) Bridge the hub's fleet/Executor MCP (/mcp).
  --mode issues  Bridge the hub's universal issue-bus and ephemeral signal MCP (/mcp/issues)
                  so any agent (fleet-managed or external) can claim, work, signal, and update issues.

Hub URL:   --controller, else $SYRE_URL, else the worker config's controller_url
           (ws:// -> http://, trailing /ws/worker removed).
Token:     --token, else $SYRE_TOKEN. With neither set, requests are sent
           unauthenticated, which only works against a hub started with --no-auth.
Actor:     --actor, else $SYRE_ACTOR (used in --mode issues for attribution).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadWorkerConfig(configPath)
			if err != nil {
				return err
			}
			var flagURL, flagToken *string
			if cmd.Flags().Changed("controller") {
				flagURL = &controllerURL
			}
			if cmd.Flags().Changed("token") {
				flagToken = &token
			}
			base, tok := resolveMCPBridge(cfg, flagURL, flagToken, os.Getenv)
			if tok == "" {
				fmt.Fprintln(os.Stderr, "syred mcp: no credential (--token or SYRE_TOKEN); calls will fail unless the hub runs with --no-auth")
			}
			act := strings.TrimSpace(actor)
			if act == "" {
				act = strings.TrimSpace(os.Getenv("SYRE_ACTOR"))
			}
			bcfg, err := daemonMCPBridgeConfig(base, tok, mode, act)
			if err != nil {
				return err
			}
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return mcpbridge.Run(ctx, bcfg, &mcp.StdioTransport{})
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "Path to worker TOML config file")
	cmd.Flags().StringVar(&controllerURL, "controller", "", "Syre hub URL (default $SYRE_URL, else the worker config controller_url)")
	cmd.Flags().StringVar(&token, "token", "", "Syre hub device or MCP credential (default $SYRE_TOKEN; machine credentials are not accepted)")
	cmd.Flags().StringVar(&mode, "mode", "fleet", "MCP tool profile: fleet or issues")
	cmd.Flags().StringVar(&actor, "actor", "", "Agent actor identity for --mode issues (default $SYRE_ACTOR)")
	return cmd
}

// resolveMCPBridge picks the hub base URL and bearer token for `syred mcp`. The token is
// a device credential (flag, then SYRE_TOKEN); the machine credential is never used
// because the hub's /api rejects it.
func resolveMCPBridge(cfg config.WorkerConfig, flagURL, flagToken *string, getenv func(string) string) (base, token string) {
	switch {
	case flagURL != nil && strings.TrimSpace(*flagURL) != "":
		base = *flagURL
	case strings.TrimSpace(getenv("SYRE_URL")) != "":
		base = getenv("SYRE_URL")
	default:
		base = cfg.ControllerURL
	}
	base = strings.TrimSpace(base)
	base = strings.Replace(base, "ws://", "http://", 1)
	base = strings.Replace(base, "wss://", "https://", 1)
	base = strings.TrimSuffix(strings.TrimSuffix(base, "/"), "/ws/worker")
	if base == "" {
		base = "http://127.0.0.1:8420"
	}

	if flagToken != nil {
		token = strings.TrimSpace(*flagToken)
	} else {
		token = strings.TrimSpace(getenv("SYRE_TOKEN"))
	}
	return base, token
}
