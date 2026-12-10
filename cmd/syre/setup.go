package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/spf13/cobra"
)

// syre setup / syre uninstall (SYR-14MKP): a one-command local install of the hub, this
// machine's syred and a desktop launcher. The steps live in internal/setup; this file
// wires them to the real system and the hub on this machine.

func newSetupCmd() *cobra.Command {
	var o setup.Options
	var status bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Install Syre for this user: binaries, hub and syred at logon, and an app launcher",
		Long: `Set Syre up on this machine as a desktop app, without prompts:

  1. Copy syre and syred to a stable per-user place: ~/.local/bin (Linux),
     ~/Applications/Syre.app/Contents/MacOS (macOS), %LOCALAPPDATA%\Programs\Syre
     (Windows, added to your Path). A syre that Homebrew, mise, winget or a .deb,
     .rpm or Arch package installed stays where it is: the services and the
     launcher run the package manager's stable path ($(brew --prefix)/bin, the
     mise shims, WinGet\Links, /usr/bin), and a package's own .desktop file is
     the launcher. Run setup again after upgrading the package to restart the
     hub and syred on the new version.
  2. Create the Syre home, ~/.syre, and the hub's config in it, hub.toml (readable
     only by you), and start the hub at logon: a systemd user unit, a LaunchAgent
     or a logon Scheduled Task. The hub listens on 127.0.0.1 (this machine only;
     Tailscale Serve works with that), or on every interface with --lan, at port
     8420, or the next free one when another user's hub (or another program) has
     it; the address is kept in hub.toml for later runs.
  3. Add this machine to the hub, which installs its syred (` + "`syred install`" + `).
  4. Install a launcher that runs ` + "`syre open`" + `: an app menu entry and icons (Linux),
     ~/Applications/Syre.app (macOS), a Start menu shortcut and an Apps & features
     entry (Windows).
  5. Run ` + "`syre open`" + `.

Run it again at any time: it changes only what is missing or out of date, so it repairs
a removed part and upgrades to the syre it is run from: it stops the running hub, waits
until it has exited, starts the new one and checks that the hub answering is the new
process of this build, then replaces this machine's syred the same way. It reports
success only when both run this build, and otherwise says which one is not running.
` + "`syre uninstall`" + ` removes it all.`,
		Example: `  syre setup
  syre setup --dry-run
  syre setup --status
  syre setup --no-service --no-open`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newSystemSetup(cmd, o, false)
			if err != nil {
				return err
			}
			if status {
				return s.Status(cmd.Context())
			}
			if !o.DryRun {
				quitRunningApp(s.Layout.ConfigDir)
			}
			return s.Run(cmd.Context())
		},
	}
	f := cmd.Flags()
	f.BoolVar(&o.NoService, "no-service", false, "Don't start the hub and syred at logon (`syre open` starts them on demand)")
	f.BoolVar(&o.NoLauncher, "no-launcher", false, "Don't install the app launcher")
	f.BoolVar(&o.NoOpen, "no-open", false, "Don't run `syre open` at the end")
	f.BoolVar(&o.DryRun, "dry-run", false, "Print every file, service and registry change setup would make, and change nothing")
	f.BoolVar(&o.Interactive, "interactive", false, "Ask before starting at logon, adding the launcher and opening Syre")
	f.BoolVar(&o.DesktopShortcut, "desktop-shortcut", false, "Windows: also put a shortcut on the desktop")
	f.BoolVar(&o.LAN, "lan", false, "Let the hub listen on every interface, so phones and machines on your network reach it (default: this machine only)")
	f.BoolVar(&o.RemovePWA, "remove-pwa", false, "Remove a browser's installed Syre app (Chrome, Edge) for this hub: the Syre app replaces it")
	f.BoolVar(&status, "status", false, "Report each part (binaries, hub service, syred service, launcher) and change nothing")
	return cmd
}

func newUninstallCmd() *cobra.Command {
	var o setup.Options
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove what `syre setup` installed (keeps your data unless --purge)",
		Long: "Remove the launcher, the hub and syred logon services and the binaries `syre setup`\n" +
			"installed. The hub's data (machines, sessions, tokens), the config and the logs are\n" +
			"kept, so a later `syre setup` picks up where you left off; --purge removes them too,\n" +
			"and runs `syred uninstall --all`: every syred identity on this account (every name,\n" +
			"and those of containers sharing this home), with its credential and state, then\n" +
			"syred's shared files.\n\n" +
			"Before the binaries go, it closes this home's Syre app window and stops its tray icon\n" +
			"and any hub or syred of the home started by hand: each is asked to quit, and ended\n" +
			"when it has not after 10 seconds (the output says which were ended). If one keeps\n" +
			"running, the binaries and the home stay and the command fails naming it; a --purge\n" +
			"that cannot remove the home fails naming the file, what holds it, and what is left.\n\n" +
			"When everything in the home is gone but the empty directory itself is still open in\n" +
			"another program (on Windows, one whose working directory it is, such as a terminal\n" +
			"left in it), the data is removed and the purge succeeds: it says which program holds\n" +
			"the directory, which goes when that program lets go of it (or delete it yourself).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.NoOpen = true
			s, err := newSystemSetup(cmd, o, true)
			if err != nil {
				return err
			}
			// Run from inside the home, this process would hold it itself.
			syrehome.LeaveHome(s.Layout.ConfigDir)
			return s.Uninstall(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&o.Purge, "purge", false, "Also remove the hub's data, the config, the logs and this machine's syred identity")
	cmd.Flags().BoolVar(&o.DryRun, "dry-run", false, "Print what would be removed and change nothing")
	return cmd
}

// newSystemSetup wires internal/setup to this machine.
func newSystemSetup(cmd *cobra.Command, o setup.Options, uninstall bool) (*setup.Setup, error) {
	out := cmd.OutOrStdout()
	cfgDir, err := configDir()
	if err != nil {
		return nil, err
	}
	layout, err := setup.DefaultLayout(runtime.GOOS, cfgDir)
	if err != nil {
		return nil, err
	}
	// Setup installs syred (with this process's environment) in the same home as the
	// hub; a non-default one goes into hub.toml so the hub manages that syred.
	if len(syrehome.HomeArgs(syrehome.StateDir())) > 0 {
		layout.SyredHome = syrehome.StateDir()
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	bin, err := setup.ResolveBinaries(layout, self)
	if err != nil {
		if !uninstall {
			return nil, err
		}
		// Uninstall removes whatever is in the stable place, whichever syre runs it.
		bin = setup.Binaries{
			Syre:  filepath.Join(layout.BinDir, layout.Exe("syre")),
			Syred: filepath.Join(layout.BinDir, layout.Exe("syred")),
		}
		bin.FromSyre, bin.FromSyred = bin.Syre, bin.Syred
	}
	env, err := install.DefaultEnv()
	if err != nil {
		return nil, err
	}
	runner := install.ExecRunner{}
	in := &install.Installer{Runner: runner, Env: env, Out: out}
	host, _ := os.Hostname()
	return &setup.Setup{
		Layout:    layout,
		Bin:       bin,
		Opts:      o,
		Version:   version,
		Out:       out,
		In:        cmd.InOrStdin(),
		Runner:    runner,
		Services:  in,
		Syred:     setup.SystemSyred{Installer: in, Runner: runner, Exe: bin.Syred, Hostname: host},
		Hub:       localHubAPI{hubConfig: layout.HubConfigPath(), ports: systemPorts{tokensFiles: hubTokensFiles(layout)}},
		Ports:     systemPorts{tokensFiles: hubTokensFiles(layout)},
		Registry:  setup.SystemRegistry(),
		LookPath:  exec.LookPath,
		PATH:      os.Getenv("PATH"),
		LoginPATH: loginShellPATH,
		Shell:     os.Getenv("SHELL"),
		ZDOTDIR:   os.Getenv("ZDOTDIR"),
		Open: func(ctx context.Context) error {
			return runInstalledOpen(ctx, bin.Syre, out)
		},
		ScheduleDelete: install.ScheduleDeleteOnExit,
		HubSchema:      sqlite.SchemaChecksum(),
		Tray:           systemTray{home: layout.ConfigDir, exe: bin.Syre},
		Apps:           systemApps{home: layout.ConfigDir, appDir: layout.AppDir},
		Procs:          running.OSProcs{},
		Holders:        setup.FileHolders,
		EndHolder:      endProcess,
		PreviousBuild: func() []string {
			exes := []string{bin.Syre, bin.Syred}
			if !uninstall {
				if host := refreshAppHost(layout.ConfigDir); host != "" {
					exes = append(exes, host)
				}
			}
			return setup.PreviousBuildProcesses(exes)
		},
	}, nil
}

// systemTray is setup.Tray for this home's tray icon (internal/tray).
type systemTray struct{ home, exe string }

func (t systemTray) Wanted() bool { return tray.WantsTray(nil) }

func (t systemTray) Current() (setup.TrayState, bool) {
	o, ok := tray.Current(t.home)
	return setup.TrayState{PID: o.PID, Version: o.Version}, ok
}

func (t systemTray) RequestStop() error { return tray.RequestStop(t.home) }

func (t systemTray) Kill(pid int) error { return running.OSProcs{}.Kill(pid) }

func (t systemTray) Start() error {
	tray.Launch(t.home, t.exe, nil)
	return nil
}

// systemApps is setup.Apps for this home's app windows (appprocs_*.go).
type systemApps struct{ home, appDir string }

func (a systemApps) Running() []setup.Proc { return appProcesses(a.home, a.appDir) }

func (a systemApps) Quit(p setup.Proc) error { return quitAppProcess(a.home, p) }

func (a systemApps) Kill(p setup.Proc) error { return running.OSProcs{}.Kill(p.PID) }

// runInstalledOpen runs `syre open` with the installed syre, so a hub it starts runs
// the installed binary rather than the one setup was run from.
func runInstalledOpen(ctx context.Context, syre string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, hubStartTimeout+15*time.Second)
	defer cancel()
	c := executil.CommandContext(ctx, syre, "open")
	c.Stdout, c.Stderr = out, out
	return c.Run()
}

// localHubAPI is setup.Hub for the hub on this machine.
type localHubAPI struct {
	// hubConfig is the config the setup hub runs with.
	hubConfig string
	// ports tells this user's hub from another user's on the default port.
	ports systemPorts
}

// url is where the setup hub listens (setupHubURL).
func (h localHubAPI) url() string { return setupHubURL(h.hubConfig) }

// setupHubURL is where the hub `syre setup` configured listens: the listen address in
// its config, which setup pins (SYR-X3J64: a hub moved off :8420 must not be confused
// with another user's hub on the default port), else what a hub on this machine
// recorded once up, else the default.
func setupHubURL(hubConfig string) string {
	if u := configHubURL(hubConfig); u != "" {
		return u
	}
	if u := loadLocalHub().URL; u != "" {
		return u
	}
	return defaultHubURL
}

// configHubURL is the loopback URL of the listen address in a hub config ("" when the
// file or the address is missing).
func configHubURL(hubConfig string) string {
	if hubConfig == "" {
		return ""
	}
	if filepath.Base(hubConfig) == hubConfigName {
		hubConfig = setupHubConfig(filepath.Dir(hubConfig))
	}
	if _, err := os.Stat(hubConfig); err != nil {
		return ""
	}
	cfg, err := config.LoadControllerConfig(hubConfig)
	if err != nil || cfg.ListenAddr == "" {
		return ""
	}
	return listenURL(cfg.ListenAddr)
}

// setupHubConfig is the hub's config in the Syre home cfgDir: `syre serve` reads it
// without --config, and `syre setup` writes it.
func setupHubConfig(cfgDir string) string {
	return (setup.Layout{HubDir: cfgDir}).HubConfigPath()
}

// hubConfigName is the hub config's name in the Syre home.
const hubConfigName = "hub.toml"

// hubTokensFiles are where this user's hub keeps its recovery key: next to the setup
// hub's database (also where `syre open` runs a hub), and the one a hub on this
// machine last recorded.
func hubTokensFiles(l setup.Layout) []string {
	files := []string{filepath.Join(l.HubDir, tokensFileName)}
	if cfg, err := loadServeConfig(l.HubConfigPath()); err == nil {
		files = append(files, resolveTokensFile(cfg))
	}
	if f := loadLocalHub().TokensFile; f != "" {
		files = append(files, f)
	}
	return files
}

// systemPorts is setup.Ports for this machine.
type systemPorts struct {
	// tokensFiles may hold this user's hub's recovery key.
	tokensFiles []string
}

// Holder implements setup.Ports. A Syre hub on the port is this user's when it accepts
// the recovery key from this user's tokens file (readable only by them); any other hub
// belongs to another user (or another hub this user cannot sign in to).
func (p systemPorts) Holder(ctx context.Context, port int) setup.PortHolder {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	d := net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		// Nothing on loopback; the hub listens on all interfaces, so bind-test those.
		ln, lerr := net.Listen("tcp", ":"+strconv.Itoa(port))
		if lerr != nil {
			return setup.PortOther
		}
		_ = ln.Close()
		return setup.PortFree
	}
	_ = conn.Close()
	url := "http://" + addr
	if !hubHealthy(ctx, url) {
		return setup.PortOther
	}
	for _, f := range p.tokensFiles {
		saved, err := readTokensFile(f)
		if err != nil || saved.RecoveryKey == "" {
			continue
		}
		c := newHubClient(hubTarget{URL: url, Token: saved.RecoveryKey}, audit.SourceCLI)
		if _, err := c.FleetStatus(ctx); err == nil {
			return setup.PortOwnHub
		}
	}
	return setup.PortOtherHub
}

// listenURL is the loopback URL a CLI on this machine reaches a listen address at.
func listenURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Healthy reports whether this user's hub answers. With no hub.toml and no recorded
// hub, the URL is the default port, which another user's hub may hold on a shared
// machine (SYR-X3J64); that one counts only if it accepts this user's recovery key, so
// `syre setup --status` on a fresh account does not report another user's hub as
// running, nor `syre uninstall --purge` as "still running".
func (h localHubAPI) Healthy(ctx context.Context) bool {
	recorded := configHubURL(h.hubConfig) != "" || loadLocalHub().URL != ""
	return h.healthyAt(ctx, h.url(), recorded)
}

func (h localHubAPI) healthyAt(ctx context.Context, url string, recorded bool) bool {
	if !hubHealthy(ctx, url) {
		return false
	}
	if recorded {
		return true
	}
	_, ps, err := net.SplitHostPort(strings.TrimPrefix(url, "http://"))
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil {
		return false
	}
	return h.ports.Holder(ctx, port) == setup.PortOwnHub
}

// Info implements setup.Hub: the version and process instance the hub that answers
// reports on /api/health.
func (h localHubAPI) Info(ctx context.Context) (setup.HubInfo, error) {
	if !h.Healthy(ctx) {
		return setup.HubInfo{}, fmt.Errorf("the hub does not answer at %s", h.url())
	}
	hctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, h.url()+"/api/health", nil)
	if err != nil {
		return setup.HubInfo{}, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return setup.HubInfo{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return setup.HubInfo{}, fmt.Errorf("%s/api/health: %s", h.url(), res.Status)
	}
	var body struct {
		Version  string `json:"version"`
		Instance string `json:"instance"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return setup.HubInfo{}, fmt.Errorf("%s/api/health: %w", h.url(), err)
	}
	return setup.HubInfo{Version: body.Version, Instance: body.Instance}, nil
}

// LocalMachine implements setup.Hub: the machine the hub starts locally, from its fleet.
func (h localHubAPI) LocalMachine(ctx context.Context) (setup.MachineState, error) {
	if !h.Healthy(ctx) {
		return setup.MachineState{}, fmt.Errorf("the hub is not running")
	}
	fleet, err := newHubClient(resolveHub(h.url(), "", ""), audit.SourceCLI).FleetStatus(ctx)
	if err != nil {
		return setup.MachineState{}, err
	}
	for _, w := range fleet.Workers {
		if w.Launch == "local" {
			return setup.MachineState{Registered: true, Online: w.Status == store.WorkerOnline, Version: w.Version, LaunchError: w.LaunchError, WorkerID: w.ID}, nil
		}
	}
	return setup.MachineState{}, nil
}

func (h localHubAPI) AddLocalMachine(ctx context.Context) (bool, error) {
	c := newHubClient(resolveHub(h.url(), "", ""), audit.SourceCLI)
	var res struct {
		State string `json:"state"`
	}
	if err := c.DoJSON(ctx, http.MethodPost, "/api/workers/local", struct{}{}, &res); err != nil {
		return false, friendlyAPIError(err)
	}
	// "starting": the hub runs `syred install` in the background; "connected": it
	// attached to the syred that runs.
	return res.State == store.LaunchStateStarting, nil
}

// loginShellPATH is the PATH a new terminal gets: the login shell's, asked for in a
// login, interactive shell (rc files can add to it), with a short timeout. "" when it
// can't be read (setup then uses its own PATH).
func loginShellPATH() string {
	sh := os.Getenv("SHELL")
	if sh == "" || runtime.GOOS == "windows" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const mark = "__SYRE_PATH__"
	cmd := executil.CommandContext(ctx, sh, "-l", "-i", "-c", "printf '"+mark+"%s"+mark+"' \"$PATH\"")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	s := string(out)
	i := strings.Index(s, mark)
	j := strings.LastIndex(s, mark)
	if i < 0 || j <= i {
		return ""
	}
	return s[i+len(mark) : j]
}

// endProcess ends pid (a process that holds a file in a home --purge removes).
func endProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
