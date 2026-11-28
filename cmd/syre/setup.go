package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/setup"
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
     (Windows, added to your Path).
  2. Create the hub's data directory and config (readable only by you) and start the
     hub at logon: a systemd user unit, a LaunchAgent or a logon Scheduled Task.
  3. Add this machine to the hub, which installs its syred (` + "`syred install`" + `).
  4. Install a launcher that runs ` + "`syre open`" + `: an app menu entry and icons (Linux),
     ~/Applications/Syre.app (macOS), a Start menu shortcut and an Apps & features
     entry (Windows).
  5. Run ` + "`syre open`" + `.

Run it again at any time: it changes only what is missing or out of date, so it repairs
a removed part and upgrades to the syre it is run from. ` + "`syre uninstall`" + ` removes it all.`,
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
			"and runs `syred uninstall` for this machine's syred identity.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.NoOpen = true
			s, err := newSystemSetup(cmd, o, true)
			if err != nil {
				return err
			}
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
		Layout:   layout,
		Bin:      bin,
		Opts:     o,
		Version:  version,
		Out:      out,
		In:       cmd.InOrStdin(),
		Runner:   runner,
		Services: in,
		Syred:    setup.SystemSyred{Installer: in, Runner: runner, Exe: bin.Syred, Hostname: host},
		Hub:      localHubAPI{hubConfig: layout.HubConfigPath()},
		Registry: setup.SystemRegistry(),
		LookPath: exec.LookPath,
		PATH:     os.Getenv("PATH"),
		Open: func(ctx context.Context) error {
			return runInstalledOpen(ctx, bin.Syre, out)
		},
		ScheduleDelete: install.ScheduleDeleteOnExit,
	}, nil
}

// runInstalledOpen runs `syre open` with the installed syre, so a hub it starts runs
// the installed binary rather than the one setup was run from.
func runInstalledOpen(ctx context.Context, syre string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, hubStartTimeout+15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, syre, "open")
	c.Stdout, c.Stderr = out, out
	return c.Run()
}

// localHubAPI is setup.Hub for the hub on this machine.
type localHubAPI struct {
	// hubConfig is the config the setup hub runs with.
	hubConfig string
}

// url is where the hub listens: what it recorded once up, else the listen address in
// its config (a hub moved off :8420 must not be confused with another user's hub on
// the default port), else the default.
func (h localHubAPI) url() string {
	if u := loadLocalHub().URL; u != "" {
		return u
	}
	if h.hubConfig != "" {
		if _, err := os.Stat(h.hubConfig); err == nil {
			if cfg, err := config.LoadControllerConfig(h.hubConfig); err == nil && cfg.ListenAddr != "" {
				if u := listenURL(cfg.ListenAddr); u != "" {
					return u
				}
			}
		}
	}
	return defaultHubURL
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

func (h localHubAPI) Healthy(ctx context.Context) bool { return hubHealthy(ctx, h.url()) }

func (h localHubAPI) LocalMachine(ctx context.Context) (bool, error) {
	if !h.Healthy(ctx) {
		return false, fmt.Errorf("the hub is not running")
	}
	fleet, err := newHubClient(resolveHub(h.url(), "", ""), auditSourceCLI).FleetStatus(ctx)
	if err != nil {
		return false, err
	}
	for _, w := range fleet.Workers {
		if w.Launch == "local" {
			return true, nil
		}
	}
	return false, nil
}

func (h localHubAPI) LocalMachineOnline(ctx context.Context) bool {
	fleet, err := newHubClient(resolveHub(h.url(), "", ""), auditSourceCLI).FleetStatus(ctx)
	if err != nil {
		return false
	}
	for _, w := range fleet.Workers {
		if w.Launch == "local" {
			return w.Status == "online"
		}
	}
	return false
}

func (h localHubAPI) AddLocalMachine(ctx context.Context) error {
	c := newHubClient(resolveHub(h.url(), "", ""), auditSourceCLI)
	return friendlyAPIError(c.DoJSON(ctx, http.MethodPost, "/api/workers/local", struct{}{}, nil))
}
