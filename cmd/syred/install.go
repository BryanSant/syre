package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/elevate"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/pkgmgr"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// installOnlyFlags are flags of install (and join) itself, never persisted as run flags.
var installOnlyFlags = map[string]bool{
	"status": true, "service": true, "user": true, "password-stdin": true,
	"no-start": true, "no-linger": true, "dry-run": true,
	"foreground": true, "no-elevate": true,
}

// installFlags are install's own flags; join accepts them too.
type installFlags struct {
	showStatus    bool
	service       bool
	account       string
	passwordStdin bool
	noStart       bool
	noLinger      bool
	dryRun        bool
	noElevate     bool
}

func (f *installFlags) bind(fs *pflag.FlagSet) {
	fs.BoolVar(&f.showStatus, "status", false, "Show whether syred is installed and running (same as `syred status`)")
	fs.BoolVar(&f.service, "service", false, "Windows: install a native service running as --user instead of a scheduled task (needs administrator rights: asks for approval (UAC) at the desktop)")
	fs.StringVar(&f.account, "user", "", `Windows --service: account to run as, e.g. .\alice or DOMAIN\alice`)
	fs.BoolVar(&f.passwordStdin, "password-stdin", false, "Windows --service: read the account password from stdin instead of prompting")
	fs.BoolVar(&f.noStart, "no-start", false, "Register only; start at the next login/boot")
	fs.BoolVar(&f.noLinger, "no-linger", false, "Linux: do not run `loginctl enable-linger`")
	fs.BoolVar(&f.dryRun, "dry-run", false, "Print the definition and config that would be installed and change nothing")
	fs.BoolVar(&f.noElevate, "no-elevate", false, "Windows --service: never ask for approval (UAC); without administrator rights, print what to do instead")
}

func newInstallCmd() *cobra.Command {
	var f installFlags
	// install accepts every `run` flag; sharing run's flag set keeps them in sync.
	runCmd := newRunCmd()
	cmd := &cobra.Command{
		Use:   "install [run flags]",
		Short: "Start syred automatically as the current user (systemd user unit, LaunchAgent, or Windows scheduled task/service)",
		Long: `Register syred to start automatically as the current user, so agent CLIs use your
logins (profile, keychain, Credential Manager), and start it now.

  Linux    systemd user unit ~/.config/systemd/user/syred.service, enabled with
           systemctl --user enable; lingering is enabled when allowed (--no-linger to skip)
  macOS    LaunchAgent ~/Library/LaunchAgents/dev.syre.syred.plist in gui/<uid>,
           logs in ~/.syre/logs/
  Windows  Scheduled Task \syred (no console window), logs in
           %USERPROFILE%\.syre\logs. Run elevated (an administrator over SSH, or
           an elevated terminal) it is an S4U task: it starts at boot and runs whether
           or not you are signed in, with no stored password. Otherwise it is a logon
           task that only runs while you are signed in. Or, with --service --user .\NAME, a
           native service running as that account (needs administrator rights: in
           a terminal at the desktop it asks for approval (UAC) and shows the result
           there; over SSH, connect as an administrator)

The run flags given here (--controller, --name, --sandbox, --tag, ...) are written to a
per-user config file in the Syre home, ~/.syre/syred.toml, readable only by you (0600,
or a user-only ACL on Windows), which the daemon reads with --config. --config merges an existing TOML file into it.

Without --controller the daemon serves the hub on its local socket and the hub
attaches to it (directly on its own machine, over SSH elsewhere): this is how the hub
installs syred itself. With --controller it connects out to the hub with this
machine's own credential: to add a machine the hub cannot reach over SSH, use
` + "`syred join <hub-url> <code>`" + ` with a code from Add machine → Manual, which saves the
credential and runs this install.

--name other than the hostname installs a separate instance (syred-<name>), so
several daemons can run side by side. Re-running install updates the instance in place.`,
		Example: `  syred join https://hub.example.ts.net ABCD-EFGH
  syred install --controller wss://hub.example.ts.net/ws/worker --sandbox
  syred install --name sandboxed --sandbox --controller wss://hub/ws/worker
  syred.exe install --service --user .\builder --controller wss://hub/ws/worker
  syred status
  syred uninstall`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInstall(cmd, &f)
		},
	}
	cmd.Flags().AddFlagSet(runCmd.Flags())
	_ = cmd.Flags().MarkHidden("log-file")
	f.bind(cmd.Flags())
	return cmd
}

// runInstall is `syred install` with the run flags and install flags parsed into cmd's
// flag set (join runs it too, after saving the credential).
func runInstall(cmd *cobra.Command, f *installFlags) error {
	ctx := cmd.Context()
	fs := cmd.Flags()
	if f.showStatus {
		name, _ := fs.GetString("name")
		return printInstallStatus(ctx, cmd.OutOrStdout(), name, f.service, statusStart{}, false)
	}
	if f.passwordStdin && !f.service {
		return errors.New("--password-stdin only applies with --service")
	}
	stdin := bufio.NewReader(cmd.InOrStdin())
	if f.service && !f.dryRun && install.ServiceSupported {
		if strings.TrimSpace(f.account) == "" {
			return errors.New("--service needs --user, the account to run as (e.g. --user .\\alice); agents use that account's CLI logins")
		}
		args := append([]string{"install"}, flagArgs(fs, newInstallCmd().Flags(), map[string]bool{"password-stdin": true, "no-elevate": true})...)
		handled, err := maybeElevate(cmd, elevate.OpInstall, f.noElevate, args, func() (string, error) {
			return readServicePassword(stdin, f)
		})
		if handled {
			return err
		}
	}

	cfg, extra, err := buildInstallConfig(fs)
	if err != nil {
		return err
	}
	data, err := install.MarshalWorkerConfig(cfg)
	if err != nil {
		return err
	}
	runCfg, err := installedRunConfig(data)
	if err != nil {
		return err
	}
	// An outbound daemon authenticates with the credential of the identity it runs as.
	if !f.dryRun {
		// Installing (again) supersedes an earlier removal by the hub.
		worker.ClearRemovedMarker("", worker.WorkerIDFor(runCfg))
	}
	if runCfg.ControllerURL != "" && !f.dryRun {
		if _, err := worker.LoadCredential("", worker.WorkerIDFor(runCfg)); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "Warning: no machine credential yet; run syred join <hub-url> <code>")
		}
	}

	exe, err := installExecutable()
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	instance := install.InstanceFor(cfg.Name, host)
	env, err := install.DefaultEnv()
	if err != nil {
		return err
	}
	in := &install.Installer{Runner: install.ExecRunner{}, Env: env, Out: cmd.OutOrStdout()}
	spec := install.Spec{
		Instance:  instance,
		Exe:       exe,
		Config:    data,
		ExtraArgs: extra,
		NoStart:   f.noStart,
		NoLinger:  f.noLinger,
	}
	if runCfg.ControllerURL == "" {
		// The new daemon serves the hub here: the install waits until no other one does.
		spec.Socket = worker.LocalSocketPath(runCfg.StateDir, worker.WorkerIDFor(runCfg))
	}

	if f.dryRun {
		return printDryRun(cmd.OutOrStdout(), in, spec, f.service)
	}
	if f.service {
		opts := install.ServiceOptions{Account: f.account}
		// Without Windows, elevation or an account, fail before asking for a password.
		if !install.ServiceSupported || !install.IsElevated() || strings.TrimSpace(f.account) == "" {
			return in.InstallService(ctx, spec, opts)
		}
		if opts.Password, err = readServicePassword(stdin, f); err != nil {
			return err
		}
		err = in.InstallService(ctx, spec, opts)
		opts.Password = ""
		if err != nil {
			return err
		}
	} else if err := in.Install(ctx, spec); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Check it with: syred status%s\n", statusHint(cfg.Name, instance, f.service))
	return nil
}

// readServicePassword is the --service account password: the one the unelevated parent
// handed over the elevation pipe, else from stdin (--password-stdin) or a no-echo
// console prompt. It is never logged, put in argv or the environment, or written down.
func readServicePassword(stdin *bufio.Reader, f *installFlags) (string, error) {
	if elevatedRun.child && elevatedRun.password != "" {
		return elevatedRun.password, nil
	}
	if f.passwordStdin {
		return readLine(stdin)
	}
	return install.ReadPassword("Password for " + f.account + ": ")
}

func newUninstallCmd() *cobra.Command {
	var o uninstallOptions
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop syred and remove what `syred install` registered",
		Long: `Stop syred and remove the unit, LaunchAgent, scheduled task or service that
` + "`syred install`" + ` created, plus its installed config, logs, identity file,
credential and per-identity state. Pass the same --name used at install time to remove a
named instance, or --worker to remove whatever is installed for that syred identity
(the hub does this when you remove a machine; with --hub it also drops that hub's key
grant). A worker id is a UUID: each identity keeps its own in the "id" field of
~/.syre/worker-id-<name>-<isolation> (pass the value, not the file).

--all removes every syred identity installed on this account, whatever its name: each
service registration and Windows service, and the nohup daemons that hosts sharing this
home (a container and its host) started, each stopped first (a nohup daemon whose
process this host cannot see, one running in another container, loses its config and
files but keeps running until that host stops it); then every identity's
credential, state and identity file; then the shared files below. --all --dry-run
prints what it would remove and changes nothing. ` + "`syre uninstall --purge`" + ` runs it
for this machine.

Shared files (the agent hooks ` + "`syred install-hooks`" + ` added,
~/.syre/hook-events.jsonl, the syred binary if syred
installed it, and empty syre directories) are removed only when no other syred
identity remains on this account (hosts sharing a home directory, such as a container and
its host, share them); pass --keep-hooks to keep the agent hooks regardless. The rest of
~/.claude/settings.json, ~/.syre/machine-id, and any files syred did not create are
left untouched.

The services syred deployed on this account (Linux: systemd user units
syre-deploy-*.service, with their releases under ~/.syre/deploys) go with the last
identity: each is stopped, disabled and removed, and the output lists them. Nothing
would apply, check or roll them back once syred is gone, so they are never left running
silently: pass --keep-deploys to leave them running anyway (the output says they are
unmanaged).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			err := runUninstall(cmd.Context(), cmd.OutOrStdout(), o)
			if (o.service || o.all) && errors.Is(err, install.ErrServiceAccessDenied) {
				// Installed without granting this account the right to remove it
				// (another account's service): elevate the way install does.
				if handled, eerr := maybeElevate(cmd, elevate.OpUninstall, o.noElevate, o.args(), nil); handled {
					return eerr
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&o.name, "name", "", "Instance to remove: the --name given to install")
	cmd.Flags().StringVar(&o.workerID, "worker", "", "Remove everything installed for this syred identity: its worker id, the \"id\" in ~/.syre/worker-id-<name>-<isolation>")
	cmd.Flags().StringVar(&o.hubID, "hub", "", "With --worker: also remove this hub's key grant for the identity")
	cmd.Flags().BoolVar(&o.all, "all", false, "Remove every syred identity installed on this account (every name, and the nohup daemons of hosts sharing this home), then the shared files")
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "With --all: print what would be removed and change nothing")
	cmd.Flags().BoolVar(&o.keepHooks, "keep-hooks", false, "Keep the agent hooks install-hooks added")
	cmd.Flags().BoolVar(&o.keepDeploys, "keep-deploys", false, "Leave the services syred deployed here running (unmanaged) instead of stopping and removing them")
	cmd.Flags().BoolVar(&o.service, "service", false, "Windows: remove the native service instead of the logon task (no elevation needed: install granted the account the right)")
	cmd.Flags().BoolVar(&o.noElevate, "no-elevate", false, "Windows --service: never ask for approval (UAC) when the account may not remove the service; print what to do instead")
	return cmd
}

type uninstallOptions struct {
	name, workerID, hubID                                   string
	all, dryRun, keepHooks, keepDeploys, service, noElevate bool
}

// args is the uninstall command line for the elevated child.
func (o uninstallOptions) args() []string {
	args := []string{"uninstall"}
	if o.name != "" {
		args = append(args, "--name="+o.name)
	}
	if o.workerID != "" {
		args = append(args, "--worker="+o.workerID)
	}
	if o.all {
		args = append(args, "--all")
	}
	if o.hubID != "" {
		args = append(args, "--hub="+o.hubID)
	}
	if o.keepHooks {
		args = append(args, "--keep-hooks")
	}
	if o.keepDeploys {
		args = append(args, "--keep-deploys")
	}
	if o.service {
		args = append(args, "--service")
	}
	return args
}

// check rejects a command line that cannot run, before anything is printed or done: a
// --worker that is not a worker id, and --all or --dry-run with the flags they exclude.
func (o uninstallOptions) check() error {
	if o.all {
		if o.name != "" || o.workerID != "" || o.hubID != "" || o.service {
			return errors.New("--all removes every syred identity on this account: it takes no --name, --worker, --hub or --service")
		}
		return nil
	}
	if o.dryRun {
		return errors.New("--dry-run works with --all only")
	}
	if o.workerID != "" {
		return worker.CheckWorkerID("", strings.TrimSpace(o.workerID))
	}
	return nil
}

// runUninstall is `syred uninstall`.
func runUninstall(ctx context.Context, out io.Writer, o uninstallOptions) error {
	if err := o.check(); err != nil {
		return err
	}
	env, err := install.DefaultEnv()
	if err != nil {
		return err
	}
	in := &install.Installer{Runner: install.ExecRunner{}, Env: env, Out: out}
	u := &worker.Uninstaller{Installer: in, KeepHooks: o.keepHooks, KeepDeploys: o.keepDeploys}
	if o.all {
		return runUninstallAll(ctx, out, u, o.dryRun)
	}
	host, _ := os.Hostname()
	instance := install.InstanceFor(o.name, host)
	if o.service {
		if err := in.UninstallService(ctx, instance); err != nil {
			return err
		}
		o.workerID = ""
	}
	workerID := strings.TrimSpace(o.workerID)
	if workerID == "" && !o.service {
		workerID, _ = worker.LookupWorkerID(config.WorkerConfig{Name: o.name})
	}
	var rep worker.UninstallReport
	switch {
	case workerID != "":
		rep, err = u.RemoveIdentity(ctx, workerID, o.hubID)
		if err == nil && !rep.Found && o.workerID == "" && !o.service {
			// No config names this identity: remove a leftover registration of the named
			// instance, unless its config belongs to another identity (a shared home).
			if _, statErr := os.Stat(in.ConfigPath(instance)); statErr != nil {
				err = in.Uninstall(ctx, instance)
			}
		}
	case !o.service:
		if err = in.Uninstall(ctx, instance); err == nil {
			rep.Found = true
			for _, lp := range []string{in.LogPath(instance), in.LogPath(instance) + ".1"} {
				if os.Remove(lp) == nil {
					rep.Removed = append(rep.Removed, lp)
				}
			}
			err = u.RemoveSharedIfLast(ctx, &rep)
		}
	default:
		rep.Found = true
		err = u.RemoveSharedIfLast(ctx, &rep)
	}
	for _, l := range rep.Lines() {
		fmt.Fprintln(out, l)
	}
	return err
}

// runUninstallAll is `syred uninstall --all [--dry-run]`.
func runUninstallAll(ctx context.Context, out io.Writer, u *worker.Uninstaller, dryRun bool) error {
	var lines []string
	var err error
	if dryRun {
		fmt.Fprintln(out, "Dry run: nothing is changed.")
		lines, err = u.PlanAll()
	} else {
		var rep worker.UninstallReport
		rep, err = u.RemoveAll(ctx)
		lines = rep.Lines()
	}
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
	return err
}

func newStatusCmd() *cobra.Command {
	var (
		name    string
		service bool
		start   statusStart
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether syred is installed to start automatically, and whether it is running",
		Long: `Show whether syred is installed to start automatically, and whether it is running:
the start mechanism's state, or the daemon answering on its local socket.

--start starts an installed instance that is not running (schtasks /Run, systemctl
--user start, or loading its LaunchAgent again) and waits up to --wait for the daemon
before reporting.

A daemon that refused to run (the hub requires a machine credential it has none of, or
its config file is invalid) exits with status 78 and its service does not restart it;
status says why and what to do (docs/deploy.md, "A syred that refuses to run").`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printInstallStatus(cmd.Context(), cmd.OutOrStdout(), name, service, start, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the state as JSON (what the hub reads to say why a machine is offline)")
	cmd.Flags().StringVar(&name, "name", "", "Instance to inspect: the --name given to install")
	cmd.Flags().BoolVar(&service, "service", false, "Windows: inspect the native service instead of the logon task")
	cmd.Flags().BoolVar(&start.on, "start", false, "Start the installed instance if it is not running, and wait for it")
	cmd.Flags().DurationVar(&start.wait, "wait", 20*time.Second, "With --start: how long to wait for the daemon")
	return cmd
}

// statusStart is `syred status --start [--wait]`.
type statusStart struct {
	on   bool
	wait time.Duration
}

func printInstallStatus(ctx context.Context, w io.Writer, name string, service bool, start statusStart, asJSON bool) error {
	host, _ := os.Hostname()
	instance := install.InstanceFor(name, host)
	env, err := install.DefaultEnv()
	if err != nil {
		return err
	}
	in := &install.Installer{Runner: install.ExecRunner{}, Env: env, Out: w}
	var st install.Status
	switch {
	case service:
		st, err = in.ServiceStatus(ctx, instance)
	case start.on:
		st, err = in.StartAndWait(ctx, instance, install.WaitOptions{
			Wait:  start.wait,
			Alive: func(ctx context.Context) bool { return daemonAnswering(ctx, in.ConfigPath(instance), name) },
		})
	default:
		st, err = in.Status(ctx, instance)
	}
	if err != nil {
		return err
	}
	if !st.Running && daemonAnswering(ctx, st.ConfigPath, name) {
		st.Running = true
		st.Detail = strings.TrimSpace(st.Detail + " (daemon answering)")
	}
	var failure *running.Failure
	if !st.Running {
		if f, ok := running.LastFailure(running.OSProcs{}, env.ConfigDir, running.KindSyred, instance, time.Time{}); ok {
			failure = &f
		}
	}
	if asJSON {
		return json.MarshalWrite(w, running.Report{
			Instance: instance, Installed: st.Installed, Running: st.Running, PID: st.PID,
			State: st.Detail, Log: st.LogPath, Failure: failure,
		})
	}
	writeStatus(w, st)
	if failure != nil {
		writeFailure(w, env.ConfigDir, instance, *failure)
	}
	printLinkStatus(w, st.ConfigPath, name)
	return nil
}

// writeFailure says why the instance does not run (running.LastFailure): its refusal
// (writeRefusal), or how it last ended and the end of its log.
func writeFailure(w io.Writer, home, instance string, f running.Failure) {
	if f.Refused {
		writeRefusal(w, home, instance)
		return
	}
	when := f.At.Local().Format(time.RFC3339)
	if f.Code != 0 {
		fmt.Fprintf(w, "  Last exit  : status %d at %s: %s\n", f.Code, when, f.Reason)
	} else {
		fmt.Fprintf(w, "  Last exit  : %s\n", f.Reason)
	}
	if len(f.LogTail) > 0 {
		fmt.Fprintf(w, "  Log (%s), last lines:\n", f.Log)
		for _, l := range f.LogTail {
			fmt.Fprintf(w, "    %s\n", l)
		}
	}
}

// writeRefusal says why the instance does not run when it refused to (running.Refused):
// what it refused, and what to do about it.
func writeRefusal(w io.Writer, home, instance string) {
	r, ok := running.ReadRefused(home, running.KindSyred, instance)
	if !ok {
		return
	}
	fmt.Fprintf(w, "  Refused    : %s (at %s)\n", r.Reason, r.At.Local().Format(time.RFC3339))
	if r.Data == "" || r.DataUnchanged() {
		fmt.Fprintf(w, "  To fix     : %s\n", r.Remedy())
		return
	}
	fmt.Fprintf(w, "  To fix     : %s has changed since; start it: syred status --start%s\n", r.Data, statusHint(instance, instance, false))
}

func writeStatus(w io.Writer, st install.Status) {
	yesNo := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	fmt.Fprintf(w, "syred %s\n", st.Name)
	fmt.Fprintf(w, "  Mechanism  : %s\n", st.Mechanism)
	fmt.Fprintf(w, "  Installed  : %s\n", yesNo(st.Installed))
	running := yesNo(st.Running)
	if st.Running && st.PID > 0 {
		running += fmt.Sprintf(" (pid %d)", st.PID)
	}
	fmt.Fprintf(w, "  Running    : %s\n", running)
	if st.Detail != "" {
		fmt.Fprintf(w, "  State      : %s\n", st.Detail)
	}
	if st.DefinitionPath != "" && st.DefinitionPath != st.Name {
		fmt.Fprintf(w, "  Definition : %s\n", st.DefinitionPath)
	}
	fmt.Fprintf(w, "  Config     : %s\n", st.ConfigPath)
	fmt.Fprintf(w, "  Logs       : %s\n", st.LogPath)
}

func statusHint(name, instance string, service bool) string {
	s := ""
	if instance != "" {
		s += " --name " + quoteIfNeeded(name)
	}
	if service {
		s += " --service"
	}
	return s
}

func quoteIfNeeded(s string) string {
	if strings.ContainsAny(s, " \t\"'") {
		return fmt.Sprintf("%q", s)
	}
	return s
}

// buildInstallConfig turns the run flags given to install into the config to persist:
// the --config file's contents (if any), overlaid with every explicitly set flag. Flags
// without a config field are returned as extra run arguments.
func buildInstallConfig(fs *pflag.FlagSet) (config.WorkerConfig, []string, error) {
	var cfg config.WorkerConfig
	if fs.Changed("config") {
		path, _ := fs.GetString("config")
		data, err := os.ReadFile(path)
		if err != nil {
			return cfg, nil, fmt.Errorf("read --config: %w", err)
		}
		if err := config.Decode(data, &cfg); err != nil {
			return cfg, nil, fmt.Errorf("parse --config %s: %w", path, err)
		}
	}
	var extra []string
	var ferr error
	fs.Visit(func(f *pflag.Flag) {
		if installOnlyFlags[f.Name] {
			return
		}
		var err error
		switch f.Name {
		case "config", "log-file", "home":
		case "controller":
			cfg.ControllerURL, err = fs.GetString(f.Name)
		case "id":
			cfg.WorkerID, err = fs.GetString(f.Name)
		case "name":
			cfg.Name, err = fs.GetString(f.Name)
		case "host-group":
			cfg.HostGroup, err = fs.GetString(f.Name)
		case "isolation":
			cfg.Isolation, err = fs.GetString(f.Name)
		case "sandbox":
			cfg.Sandbox, err = fs.GetBool(f.Name)
		case "allowed-roots":
			cfg.AllowedRoots, err = fs.GetStringSlice(f.Name)
		case "checkout-roots":
			cfg.CheckoutRoots, err = fs.GetStringSlice(f.Name)
		case "enable-mock-driver":
			cfg.EnableMockDriver, err = fs.GetBool(f.Name)
		case "guardrails":
			cfg.Guardrails, err = fs.GetString(f.Name)
		case "tag":
			var tags []string
			tags, err = fs.GetStringSlice(f.Name)
			for _, kv := range tags {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					err = fmt.Errorf("--tag %q: want key=value", kv)
					break
				}
				if cfg.Tags == nil {
					cfg.Tags = map[string]string{}
				}
				cfg.Tags[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		default:
			// A run flag with no config field (e.g. --sandbox-allow-shell): keep it on
			// the command line. None of these are secrets.
			val := f.Value.String()
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				val = strings.Join(sv.GetSlice(), ",")
			}
			extra = append(extra, "--"+f.Name+"="+val)
		}
		if err != nil && ferr == nil {
			ferr = err
		}
	})
	if ferr != nil {
		return cfg, nil, ferr
	}
	// A daemon installed with a non-default home (--home / $SYRE_HOME) keeps it.
	extra = append(extra, syrehome.HomeArgs(syrehome.StateDir())...)
	return cfg, extra, nil
}

// installedRunConfig is the config `run` will load from the persisted data: defaults
// overlaid with it, validated.
func installedRunConfig(data []byte) (config.WorkerConfig, error) {
	full := config.DefaultWorkerConfig()
	if err := toml.Unmarshal(data, &full); err != nil {
		return full, err
	}
	if full.Tags == nil {
		full.Tags = map[string]string{}
	}
	if err := full.Validate(); err != nil {
		return full, fmt.Errorf("invalid worker config: %w", err)
	}
	return full, nil
}

// installExecutable is the absolute, symlink-resolved path of this syred binary,
// which the definition will run. A binary from `go run` or a temp dir would vanish.
// A package manager's versioned copy (Homebrew Cellar, mise installs, winget
// Packages) is replaced by its stable path ($(brew --prefix)/bin, the mise shim, the
// winget alias), so the service survives the next upgrade.
func installExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate the syred binary: %w", err)
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return "", err
	}
	exe = pkgmgr.StableSyred(pkgmgr.SystemEnv(), exe)
	if strings.Contains(exe, "go-build") {
		return "", fmt.Errorf("%s looks like a `go run` build that will be deleted; build or install syred first (go build ./cmd/syred) and run install from that binary", exe)
	}
	if tmp := os.TempDir(); tmp != "" && strings.HasPrefix(strings.ToLower(exe), strings.ToLower(filepath.Clean(tmp))+string(filepath.Separator)) {
		fmt.Fprintf(os.Stderr, "Warning: %s is in the temp directory; the installed daemon runs this exact file, so move it somewhere permanent first if the temp dir gets cleaned.\n", exe)
	}
	return exe, nil
}

func printDryRun(w io.Writer, in *install.Installer, spec install.Spec, service bool) error {
	if service {
		fmt.Fprintln(w, "--dry-run with --service: would create the Windows service syred"+suffix(spec.Instance)+" running:")
		fmt.Fprintf(w, "  %s run --config <%%ProgramData%%\\syre\\syred%s.toml> --log-file <...> %s\n", spec.Exe, suffix(spec.Instance), strings.Join(spec.ExtraArgs, " "))
	} else {
		path, content, err := in.Render(spec)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "# %s\n%s\n", path, content)
		fmt.Fprintf(w, "# %s (readable only by you)\n", in.ConfigPath(spec.Instance))
	}
	_, _ = w.Write(spec.Config)
	return nil
}

func suffix(instance string) string {
	if instance == "" {
		return ""
	}
	return "-" + instance
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", errors.New("stdin was empty")
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// runDaemon runs the daemon until it stops: under the Windows service control manager
// when started by it, otherwise until SIGINT/SIGTERM (on Windows also console close,
// logoff and shutdown, which Go delivers as SIGTERM).
func runDaemon(run func(context.Context) error) error {
	if handled, err := install.RunAsServiceIfNeeded(run); handled {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// Under the Windows logon task, also stop cleanly when the hidden conhost is ended.
	ctx, stop := install.StopWithHeadlessHost(ctx)
	defer stop()
	return run(ctx)
}

// logRotateSize is the size above which the log is moved aside (one previous generation).
var logRotateSize int64 = 10 << 20

// logFile is --log-file (a detached daemon under Task Scheduler or the SCM has no usable
// stderr), appended to and moved aside to <path>.1 whenever it would grow past
// logRotateSize, at start and while the daemon runs. A crash is written to the current
// file.
type logFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

// openLogFile opens --log-file for appending, moving an oversized one aside first.
func openLogFile(path string) (*logFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	l := &logFile{path: path}
	if fi, err := os.Stat(path); err == nil && fi.Size() > logRotateSize {
		rotateLog(path)
	}
	if err := l.open(); err != nil {
		return nil, err
	}
	fmt.Fprintf(l, "\n--- syred %s starting %s ---\n", version, time.Now().Format(time.RFC3339))
	return l, nil
}

func rotateLog(path string) {
	_ = os.Remove(path + ".1")
	_ = os.Rename(path, path+".1")
}

func (l *logFile) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	l.f, l.size = f, 0
	if fi, err := f.Stat(); err == nil {
		l.size = fi.Size()
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
	return nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	if l.size > 0 && l.size+int64(len(p)) > logRotateSize {
		// Closed first, crash output's duplicate handle included: Windows cannot rename a
		// file this process holds open.
		_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
		_ = l.f.Close()
		rotateLog(l.path)
		if err := l.open(); err != nil {
			l.f = nil
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// Close closes the log and stops writing a crash to it.
func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
	err := l.f.Close()
	l.f = nil
	return err
}

// newStartDetachedCmd is `syred start-detached --config <file>`: the SSH and guest
// bootstraps' start of syred on a POSIX host with no systemd user manager (install's
// StartDetached), under the same registration lock as installs.
func newStartDetachedCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:    "start-detached --config <file>",
		Short:  "Start syred detached (no service manager) from a bootstrap's config, ending the one running from it",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			exe, err := installExecutable()
			if err != nil {
				return err
			}
			env, err := install.DefaultEnv()
			if err != nil {
				return err
			}
			in := &install.Installer{Runner: install.ExecRunner{}, Env: env, Out: cmd.OutOrStdout()}
			return in.StartDetached(cmd.Context(), exe, absFlagPath(configPath, "--config"))
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "The detached daemon's config (~/.syre/syred-nohup-<name>.toml)")
	_ = cmd.MarkFlagRequired("config")
	return cmd
}
