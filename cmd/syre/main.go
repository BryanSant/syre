package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/fleetupdate"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/logx"
	"github.com/BryanSant/syre/internal/mcpbridge"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/selfupdate"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/BryanSant/syre/internal/winapp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

var version = "dev"

func main() {
	root := newRootCmd()
	if runtime.GOOS == "windows" {
		// A click on a toast while the Syre app is not running: Windows runs the app's
		// activator command with -Embedding appended (SYR-MAZXQ).
		if args, ok := winapp.EmbeddingArgs(os.Args[1:]); ok {
			root.SetArgs(args)
		}
	}
	if err := root.Execute(); err != nil {
		var ex exitStatus
		if !errors.As(err, &ex) {
			ex = exitStatus{code: 1, err: err}
		}
		if ex.err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", "syre", ex.err)
		}
		os.Exit(ex.code)
	}
}

// exitStatus ends syre with code instead of 1, printing err first unless it is nil (a
// quiet exit).
type exitStatus struct {
	code int
	err  error
}

func (e exitStatus) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e exitStatus) Unwrap() error { return e.err }

// stdinIsTerminal reports whether syre runs in a terminal (tests replace it).
var stdinIsTerminal = func() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) }

// bareOpen is what a bare `syre` in a terminal runs: `syre open` (tests replace it).
var bareOpen = func(ctx context.Context, out io.Writer) error { return runOpen(ctx, out, openOptions{}) }

func newRootCmd() *cobra.Command {
	var home string
	rootCmd := &cobra.Command{
		// Runtime errors are printed once, by main, without the usage text.
		SilenceUsage:  true,
		SilenceErrors: true,
		Use:           "syre",
		Short:         "Syre distributed agent control plane",
		Long: "Syre distributed agent control plane.\n\n" +
			"Run in a terminal with no command, syre runs `syre open`: it starts the hub on\n" +
			"this machine if needed and opens Syre, signed in. `syre help` lists the commands.\n\n" +
			"Everything per-user lives in the Syre home, ~/.syre (%USERPROFILE%\\.syre on\n" +
			"Windows); --home or $SYRE_HOME puts it elsewhere.",
		Version: version,
		Args:    cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return setupHome(cmd, home, "syre")
		},
		// Bare `syre` in a terminal is `syre open` (SYR-EBTWV); otherwise, help.
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdinIsTerminal() {
				return cmd.Help()
			}
			return bareOpen(cmd.Context(), cmd.OutOrStdout())
		},
	}
	rootCmd.PersistentFlags().StringVar(&home, "home", "", "Syre home: where everything per-user lives (default ~/.syre, or $"+syrehome.Env+")")

	rootCmd.AddCommand(
		newServeCmd(),
		newPairCmd(),
		newFirewallCmd(),
		newLoginCmd(),
		newLogoutCmd(),
		newMCPCmd(),
		newGitCredentialCmd(),
		newBackupCmd(),
		newRestoreCmd(),
		newBlobsCmd(),
		newTokenCmd(),
		newStatusCmd(),
		newDispatchCmd(),
		newTasksCmd(),
		newSteerCmd(),
		newCancelCmd(),
		newLogsCmd(),
		newPolicyCmd(),
		newOpenCmd(),
		newAppCmd(),
		newSetupCmd(),
		newUninstallCmd(),
		newStopCmd(),
		selfupdate.NewRestartAfterCmd(),
		newSchemaChecksumCmd(),
		newProseCorpusCmd(),
		newTrayCmd(),
		newTrayStatusCmd(),
	)
	return rootCmd
}

// setupHome applies --home and makes relative home overrides absolute, logging to
// stderr.
func setupHome(cmd *cobra.Command, home, prog string) error {
	errw := cmd.ErrOrStderr()
	for _, n := range syrehome.NormalizeEnv() {
		fmt.Fprintf(errw, "%s: %s\n", prog, n)
	}
	if cmd.Flags().Changed("home") {
		abs, rel, err := syrehome.Set(home)
		if err != nil {
			return err
		}
		if rel {
			fmt.Fprintf(errw, "%s: --home %s is relative; using %s\n", prog, home, abs)
		}
	}
	return nil
}

func newServeCmd() *cobra.Command {
	var f serveFlags

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the Syre central controller hub, embedded PWA, REST/WS API, and MCP endpoint",
		Long: "Start the hub. Unless --no-auth is set it prints a one-time sign-in link (and a QR\n" +
			"code in a terminal): open it in a browser or scan it with a phone to sign in. Run\n" +
			"`syre pair` for another link at any time; signed-in browsers can add devices\n" +
			"from Settings → Devices.\n\n" +
			"After `syre stop` stopped the hub's logon service (syre setup), syre serve starts\n" +
			"that service again instead of running the hub in this terminal. `syre stop` stops\n" +
			"a hub started with syre serve.\n\n" +
			"A hub that refuses its database (made by a different Syre build) exits with status\n" +
			"78. Its logon service does not start it again while the same build would refuse the\n" +
			"same database: install another build, or delete the Syre home and re-run `syre setup`.",
		RunE: func(cmd *cobra.Command, _ []string) error { return f.run(cmd) },
	}
	f.register(cmd)
	return cmd
}

// serveFlags is syre serve's flags.
type serveFlags struct {
	configPath            string
	listenAddr            string
	dbPath                string
	sessionsDir           string
	recoveryKey           string
	tokensFile            string
	publicURL             string
	allowedOrigins        []string
	noAuth                bool
	trustTailscaleHeaders bool
	enableMCPHTTP         bool
	logFile               string
}

// register adds the flags to cmd.
func (f *serveFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&f.configPath, "config", "c", "", "Path to controller TOML config (default hub.toml in the Syre home, when it exists)")
	cmd.Flags().StringVar(&f.listenAddr, "listen", "", "HTTP/WS listen address (default "+config.DefaultListenAddr+", this machine only; e.g. :8420 for the LAN)")
	dbHelp := "SQLite database path; the tokens file and secret key go next to it (default syre.db in the Syre home"
	if def := defaultDBPath(); def != "" {
		dbHelp += ", " + def
	}
	cmd.Flags().StringVar(&f.dbPath, "db", "", dbHelp+")")
	sessHelp := "Directory for saved sessions (default sessions/ in the Syre home"
	if def := defaultSessionsDir(); def != "" {
		sessHelp += ", " + def
	}
	cmd.Flags().StringVar(&f.sessionsDir, "sessions-dir", "", sessHelp+")")
	cmd.Flags().StringVar(&f.recoveryKey, "recovery-key", "", "Emergency recovery key (default: generated into the tokens file, never printed)")
	_ = cmd.Flags().MarkHidden("recovery-key")
	cmd.Flags().StringVar(&f.tokensFile, "tokens-file", "", "File that keeps the recovery key, mode 0600 (default syre-tokens.json next to --db)")
	cmd.Flags().BoolVar(&f.noAuth, "no-auth", false, "Disable authentication (isolated local development only; binds to loopback by default)")
	cmd.Flags().BoolVar(&f.trustTailscaleHeaders, "trust-tailscale-headers", false, "Trust Tailscale-User-Login headers from Tailscale Serve (honored only from loopback peers)")
	cmd.Flags().BoolVar(&f.enableMCPHTTP, "enable-mcp-http", true, "Enable Streamable HTTP/SSE MCP endpoint at /mcp")
	cmd.Flags().StringVar(&f.publicURL, "public-url", "", "Externally reachable base URL of this controller (e.g. https://syre.example.ts.net); used in join links and as an allowed browser origin")
	cmd.Flags().StringVar(&f.logFile, "log-file", "", "Append the hub's log to this file instead of stderr")
	cmd.Flags().StringSliceVar(&f.allowedOrigins, "allowed-origin", nil, "Extra browser origin allowed to use the REST API and /ws/client (repeatable; e.g. http://localhost:4200)")
}

// config loads the hub's config and applies the flags set on cmd over it, making its
// paths and the log file's absolute (noting each it made absolute).
func (f *serveFlags) config(cmd *cobra.Command, note func(string)) (config.ControllerConfig, error) {
	f.configPath = absPath(f.configPath, "--config", note)
	cfg, err := loadServeConfig(f.configPath)
	if err != nil {
		return cfg, err
	}
	if cmd.Flags().Changed("listen") {
		cfg.ListenAddr = f.listenAddr
	}
	if cmd.Flags().Changed("db") {
		cfg.DBPath = f.dbPath
	}
	if cmd.Flags().Changed("sessions-dir") {
		cfg.SessionsDir = f.sessionsDir
	}
	if cmd.Flags().Changed("recovery-key") {
		cfg.RecoveryKey = f.recoveryKey
	}
	if cmd.Flags().Changed("no-auth") {
		cfg.NoAuth = f.noAuth
	}
	if cmd.Flags().Changed("trust-tailscale-headers") {
		cfg.TrustTailscaleHeaders = f.trustTailscaleHeaders
	}
	if cmd.Flags().Changed("enable-mcp-http") {
		cfg.EnableMCPHTTP = f.enableMCPHTTP
	}
	if cmd.Flags().Changed("tokens-file") {
		cfg.TokensFile = f.tokensFile
	}
	if cmd.Flags().Changed("public-url") {
		cfg.PublicURL = f.publicURL
	}
	if cmd.Flags().Changed("allowed-origin") {
		cfg.AllowedOrigins = f.allowedOrigins
	}
	absServePaths(&cfg, note)
	f.logFile = absPath(f.logFile, "--log-file", note)
	return cfg, nil
}

// run is syre serve: it records the hub process, opens the log, runs the hub until it
// stops and restarts on an updated binary or notes a refused database.
func (f *serveFlags) run(cmd *cobra.Command) error {
	var notes []string
	note := func(s string) { notes = append(notes, s) }
	cfg, err := f.config(cmd, note)
	if err != nil {
		return err
	}

	var hp *hubProcess
	if home, err := configDir(); err == nil {
		var done bool
		var hpNote string
		hp, done, hpNote, err = startHubProcessRecord(cmd.Context(), home, cfg.DBPath, cmd.OutOrStdout())
		if err != nil || done {
			return err
		}
		defer hp.cleanup()
		if hpNote != "" {
			note(hpNote)
		}
	}

	var logw io.Writer = os.Stderr
	if f.logFile != "" {
		// A hub run by a hidden Windows logon task has no console to log to.
		if err := os.MkdirAll(filepath.Dir(f.logFile), 0o700); err != nil {
			return err
		}
		lf, err := os.OpenFile(f.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer lf.Close()
		logw = lf
	}
	logger := logx.New(logw, slog.LevelInfo)
	for _, n := range notes {
		logger.Info(n)
	}
	if cfg.DBPath == "" {
		return errNoHome
	}
	logger.Info("Hub data: " + cfg.DBPath)
	if home, err := configDir(); err == nil {
		if to := syrehome.LeaveHome(home); to != "" {
			logger.Info("working directory moved out of the Syre home, to " + to)
		}
	}
	if err := prepareServeConfig(&cfg, logger); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// Under `syre setup`'s Windows logon task the hub's parent is conhost
	// --headless; ending the task ends only conhost, so stop with it.
	ctx, stopWithHost := install.StopWithHeadlessHost(ctx)
	defer stopWithHost()
	if hp != nil {
		// Windows has no SIGTERM: `syre stop` asks with a file (running.StopRequested).
		var stopReq context.CancelFunc
		ctx, stopReq = running.StopRequested(ctx, hp.home, running.KindHub, time.Second)
		defer stopReq()
	}
	var updateHost *fleetupdate.UpdateHost
	if hp != nil {
		updateHost = &fleetupdate.UpdateHost{Home: hp.home, Service: hp.rec.Service}
	}
	if exe, xerr := selfupdate.Executable(); xerr == nil {
		atomicfile.SweepAside(exe) // what an update or setup on Windows moved aside
	}
	err = runServe(ctx, cfg, logger, updateHost, serveListening(hp, cfg, logger))
	return f.finish(hp, cfg, logger, err)
}

// serveListening is what the hub does once it listens on addr: it records the address,
// starts the tray icon after an update, and lets the CLI on this machine find the hub.
func serveListening(hp *hubProcess, cfg config.ControllerConfig, logger *slog.Logger) func(addr net.Addr) {
	return func(addr net.Addr) {
		hp.listening(addr.String())
		if hp != nil {
			running.ClearRefused(hp.home, running.KindHub, "")
			if exe, xerr := selfupdate.Executable(); xerr == nil {
				// After a self-update: what setup installed besides the binaries.
				refreshAfterUpdate(hp.home, exe, logger)
				// The menu bar / tray icon for this home (SYR-RREKJ).
				tray.Launch(hp.home, exe, hp.rec.Service)
			}
		}
		// Let the syre CLI on this machine find the hub and its tokens file.
		if cfg.NoAuth {
			return
		}
		if err := recordLocalHub(addr.String(), resolveTokensFile(cfg)); err != nil {
			logger.Debug("could not record the local hub for the CLI", "err", err)
		}
	}
}

// finish ends syre serve once the hub stopped with err: a pending restart on the updated
// binary, else the hub's refusal of its database noted.
func (f *serveFlags) finish(hp *hubProcess, cfg config.ControllerConfig, logger *slog.Logger, err error) error {
	if r := pendingRestart; r != nil {
		// Restart on the updated binary: exiting is enough under launchd or systemd;
		// otherwise a helper or an exec starts it (selfupdate).
		logger.Info("restarting on the updated syre")
		if _, rerr := r.Prepare(); rerr != nil {
			logger.Error("could not restart on the updated syre; start it again by hand", "err", rerr)
			return rerr
		}
		return nil
	}
	return noteHubRefusal(hp, cfg.DBPath, logger, f.logFile != "", err)
}

func mcpBridgeConfig(t hubTarget) mcpbridge.Config {
	headers := map[string]string{
		"X-Syre-Client": "mcp",
		"User-Agent":    "syre/" + version,
	}
	if strings.TrimSpace(t.Token) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(t.Token)
	}
	return mcpbridge.Config{
		URL:     strings.TrimRight(t.URL, "/") + "/mcp",
		Headers: headers,
	}
}

func newMCPCmd() *cobra.Command {
	var (
		controllerURL string
		token         string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the Syre MCP server over stdio bridged to a syre controller's /mcp endpoint",
		RunE: func(_ *cobra.Command, _ []string) error {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			cfg := mcpBridgeConfig(resolveHub(controllerURL, token, ""))
			return mcpbridge.Run(ctx, cfg, &mcp.StdioTransport{})
		},
	}
	addClientFlags(cmd, &controllerURL, &token)
	return cmd
}

func newTokenCmd() *cobra.Command {
	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Rotate the recovery key or generate random tokens",
	}
	var bytesLen int
	genCmd := &cobra.Command{
		Use:   "generate",
		Short: "Generate a cryptographically random hex token",
		RunE: func(_ *cobra.Command, _ []string) error {
			tok, err := auth.GenerateToken(bytesLen)
			if err != nil {
				return err
			}
			fmt.Println(tok)
			return nil
		},
	}
	genCmd.Flags().IntVar(&bytesLen, "bytes", 32, "Number of random bytes")
	tokenCmd.AddCommand(genCmd, newTokenRotateCmd())
	return tokenCmd
}

// remoteClientFromFlags returns a client for the hub named by --url/--token or found
// automatically (see creds.go).
func remoteClientFromFlags(url, token string) *fleetapi.RemoteFleetClient {
	return newHubClient(resolveHub(url, token, ""), audit.SourceCLI)
}

func newStatusCmd() *cobra.Command {
	var url, token string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Display registered workers and fleet status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := remoteClientFromFlags(url, token)
			res, err := client.FleetStatus(cmd.Context())
			// This machine's syred may not run because it refused to (no credential, an
			// invalid config): the hub only sees it offline.
			defer writeSyredRefusals(cmd.ErrOrStderr())
			if err != nil {
				// This home's hub may not answer because it refuses its database.
				if home, herr := configDir(); herr == nil && url == "" && !hubHealthy(cmd.Context(), client.BaseURL) {
					if why := hubRefusal(home, time.Time{}); why != "" {
						return fmt.Errorf("the hub does not answer; it last refused to start: %s", why)
					}
				}
				return friendlyAPIError(err)
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSONOut(out, res)
			}
			ctrlVersion := strings.TrimSpace(res.ControllerVersion)
			if ctrlVersion == "" {
				ctrlVersion = "unknown"
			}
			fmt.Fprintf(out, "Controller version: %s\n", ctrlVersion)
			if info, ok, err := client.GitSSH(cmd.Context()); err == nil && ok {
				fmt.Fprintf(out, "Git over SSH: port %d, host key %s\n", info.Port, info.Fingerprint)
			}
			fmt.Fprintln(out)
			mismatches := 0
			w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tHOST_GROUP\tOS/ARCH\tISOLATION\tPERMISSION\tAGENTS\tACTIVE\tSTATUS\tVERSION")
			for _, wk := range res.Workers {
				if fleetupdate.VersionMismatch(res.ControllerVersion, wk.Version) {
					mismatches++
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s/%s\t%s\t%s\t%v\t%d\t%s\t%s\n",
					cmp.Or(wk.SID, wk.ID), wk.Name, wk.HostGroup, wk.OS, wk.Arch, wk.Isolation, wk.PermissionMode,
					wk.Agents, wk.ActiveTasks, wk.Status,
					workerVersionLabel(res.ControllerVersion, wk.Version))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if mismatches > 0 {
				fmt.Fprintf(out, "\nwarning: %d worker(s) run a syred version different from the controller (%s)\n",
					mismatches, ctrlVersion)
			}
			writeOfflineReasons(cmd.Context(), out, client, res.Workers)
			return nil
		},
	}
	addClientFlags(cmd, &url, &token)
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON")
	return cmd
}

// writeOfflineReasons asks the hub, for each machine that is not online, why its syred
// is not running (GET /api/workers/{id}/daemon: the hub asks the machines it starts,
// and says when it cannot ask), all at once, and prints the answers.
func writeOfflineReasons(ctx context.Context, out io.Writer, client *fleetapi.RemoteFleetClient, workers []fleetapi.WorkerStatusView) {
	var offline []fleetapi.WorkerStatusView
	for _, wk := range workers {
		if wk.Status != store.WorkerOnline {
			offline = append(offline, wk)
		}
	}
	if len(offline) == 0 {
		return
	}
	answers := make([]string, len(offline))
	var wg sync.WaitGroup
	for i, wk := range offline {
		wg.Go(func() {
			v, err := client.WorkerDaemonStatus(ctx, wk.ID)
			if err != nil {
				answers[i] = "the hub could not say: " + err.Error()
				return
			}
			answers[i] = v.Summary
		})
	}
	wg.Wait()
	fmt.Fprintf(out, "\nWhy machines are offline:\n")
	for i, wk := range offline {
		fmt.Fprintf(out, "  %s (%s): %s\n", wk.Name, cmp.Or(wk.SID, wk.ID), answers[i])
	}
}

func newDispatchCmd() *cobra.Command {
	var (
		url       string
		token     string
		agent     string
		repoPath  string
		branch    string
		prompt    string
		workerID  string
		hostGroup string
		mode      string
		wait      bool
	)
	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Dispatch a coding agent task to the fleet",
		RunE: func(_ *cobra.Command, _ []string) error {
			client := remoteClientFromFlags(url, token)
			res, err := client.DispatchTask(context.Background(), fleetapi.DispatchRequest{
				WorkerSelector: fleetapi.WorkerSelector{
					WorkerID:  workerID,
					HostGroup: hostGroup,
				},
				Agent:    agent,
				RepoPath: repoPath,
				Branch:   branch,
				Prompt:   prompt,
				Mode:     mode,
			})
			if err != nil {
				return err
			}
			if !wait {
				return writeJSONOut(os.Stdout, res)
			}
			final, err := client.GetTaskResult(context.Background(), res.TaskID, true, 300)
			if err != nil {
				return err
			}
			return writeJSONOut(os.Stdout, final)
		},
	}
	addClientFlags(cmd, &url, &token)
	cmd.Flags().StringVar(&agent, "agent", "claude", "Agent driver (claude, agy, grok, mock)")
	cmd.Flags().StringVar(&repoPath, "repo", ".", "Repository / working directory path on worker")
	cmd.Flags().StringVar(&branch, "branch", "", "Optional git branch (creates isolated checkout)")
	cmd.Flags().StringVar(&prompt, "prompt", "", "Task prompt")
	cmd.Flags().StringVar(&workerID, "worker", "", "Target worker (id or m- sid)")
	cmd.Flags().StringVar(&hostGroup, "host-group", "", "Target host group")
	cmd.Flags().StringVar(&mode, "mode", "oneshot", "Execution mode (oneshot|interactive)")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for task completion and print structured result")
	_ = cmd.MarkFlagRequired("prompt")
	return cmd
}

func newTasksCmd() *cobra.Command {
	var url, token, statusFilter, workerID string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "tasks",
		Short: "List recent and active fleet tasks",
		RunE: func(_ *cobra.Command, _ []string) error {
			client := remoteClientFromFlags(url, token)
			tasks, err := client.ListTasks(context.Background(), protocol.TaskStatus(statusFilter), workerID, limit)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSONOut(os.Stdout, tasks)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "TASK_ID\tWORKER\tAGENT\tSTATUS\tBRANCH\tELAPSED\tLAST_MILESTONE")
			for _, t := range tasks {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%ds\t%s\n",
					cmp.Or(t.TaskSID, t.TaskID), cmp.Or(t.WorkerSID, t.WorkerID), t.Agent, t.Status, t.Branch, t.ElapsedSeconds, t.LastMilestone)
			}
			return w.Flush()
		},
	}
	addClientFlags(cmd, &url, &token)
	cmd.Flags().StringVar(&statusFilter, "status", "", "Filter by status")
	cmd.Flags().StringVar(&workerID, "worker", "", "Filter by worker (id or m- sid)")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum tasks to display")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON (ids and sids)")
	return cmd
}
