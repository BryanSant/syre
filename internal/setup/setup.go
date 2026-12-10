// Package setup is `syre setup` and `syre uninstall` (SYR-14MKP): a one-command local
// install of Syre as a desktop app. It puts syre and syred in a stable per-user
// location, registers the hub to start at logon, has the hub add this machine (which
// installs its syred), and installs a launcher that runs `syre open`.
//
// Setup is a list of steps, each managing one file, directory, service, registry key or
// command. A step can check itself, apply itself and remove itself, so the same list
// drives setup (apply what is not right, which makes a second run a no-op and repairs
// a removed part), --dry-run (print what would change), --status, and uninstall.
// Everything outside plain files goes through interfaces (Services, Syred, Hub,
// Registry, install.Runner), so the plans of all three OSes are unit-tested on any OS.
package setup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/pathutil"
	"github.com/BryanSant/syre/internal/release"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/syrehome"
)

// Parts of the setup, in the order setup applies them.
const (
	PartBinaries = "binaries"
	PartPath     = "path"
	PartHub      = "hub"
	PartMachine  = "machine"
	PartLauncher = "launcher"
	// PartTray is the tray icon process (no file: it follows the hub and syred).
	PartTray = "tray"
)

// State is what a step's check found.
type State int

const (
	// OK: already as setup wants it.
	OK State = iota
	// Missing: not there; setup creates it.
	Missing
	// Outdated: there but different; setup updates it.
	Outdated
	// Warn: setup cannot fix it; it prints a warning.
	Warn
)

func (s State) String() string {
	switch s {
	case OK:
		return "ok"
	case Missing:
		return "missing"
	case Outdated:
		return "outdated"
	case Warn:
		return "warning"
	}
	return "?"
}

// verb is how setup and --dry-run describe applying a step in state s.
func (s State) verb() string {
	switch s {
	case Missing:
		return "create"
	case Outdated:
		return "update"
	case Warn:
		return "warning"
	case OK:
	}
	return "ok"
}

// Options are the setup and uninstall flags.
type Options struct {
	NoService       bool
	NoLauncher      bool
	NoOpen          bool
	DryRun          bool
	Interactive     bool
	DesktopShortcut bool
	// Purge (uninstall): also remove the hub's data, the config and the logs.
	Purge bool
	// LAN: the hub listens on all interfaces (":<port>") instead of loopback, so
	// phones and other machines on the network reach it. Applies when setup writes a
	// new hub.toml; an existing listen_addr is kept.
	LAN bool
	// RemovePWA: remove a browser's installed-app shim for this hub (SYR-MAZXQ); the
	// Syre app replaces it.
	RemovePWA bool
}

// Services registers per-user logon services (*install.Installer).
type Services interface {
	LogonServiceDefinition(install.LogonService) (string, []byte, error)
	LogonServiceStatus(context.Context, install.LogonService) (install.LogonServiceState, error)
	InstallLogonService(context.Context, install.LogonService) error
	RemoveLogonService(context.Context, install.LogonService) error
}

// SyredStatus is this machine's syred registration.
type SyredStatus struct {
	// DefinitionPath is its unit file, plist or task name.
	DefinitionPath string
	Installed      bool
	// Current: installed and running Layout's syred binary.
	Current bool
	Running bool
	Detail  string
	// LogPath is the daemon's log file ("" when unknown).
	LogPath string
}

// Syred manages this machine's syred service (`syred install`).
type Syred interface {
	Status(ctx context.Context) (SyredStatus, error)
	// Install runs `syred install --name <hostname>` (registers and (re)starts it).
	Install(ctx context.Context) error
	// Unregister removes the service and its config, keeping its identity and state.
	Unregister(ctx context.Context) error
	// Purge runs `syred uninstall --all`: every syred identity on this account, with its
	// credential and state, and then the shared files.
	Purge(ctx context.Context) error
	// Failure is why its daemon is not running, as the daemon recorded it at or after
	// since (running.LastFailure): the hub's wait for a syred it started reads the same.
	Failure(since time.Time) (running.Failure, bool)
}

// HubInfo is what the hub that answers says about itself (GET /api/health).
type HubInfo struct {
	// Version is its build.
	Version string
	// Instance is new each time a hub process starts: a restart changes it.
	Instance string
}

// MachineState is this machine as the hub reports it.
type MachineState struct {
	// Registered: the hub starts this machine's syred (launch local).
	Registered bool
	// Online: its syred is connected to the hub.
	Online bool
	// Version is the build of the connected syred ("" when unknown).
	Version string
	// LaunchError is why the hub's last start of it failed ("" when it did not).
	LaunchError string
	// WorkerID is its syred's identity ("" while not registered): the daemon keeps its
	// link state in <syred home>/run/<WorkerID>.link.json.
	WorkerID string
}

// Hub talks to the hub on this machine.
type Hub interface {
	Healthy(ctx context.Context) bool
	// Info asks the hub that answers who it is; an error when none answers.
	Info(ctx context.Context) (HubInfo, error)
	// LocalMachine reports this machine as the hub knows it.
	LocalMachine(ctx context.Context) (MachineState, error)
	// AddLocalMachine adds this machine. It reports whether the hub is starting its
	// syred: then the hub runs `syred install` in the background, and nothing else may
	// install or restart syred until it is done. False: the hub attached to a syred that
	// already runs.
	AddLocalMachine(ctx context.Context) (hubStarts bool, err error)
}

// Setup holds everything setup and uninstall need.
type Setup struct {
	Layout  Layout
	Bin     Binaries
	Opts    Options
	Version string
	Out     io.Writer
	// In answers --interactive questions.
	In io.Reader

	Runner   install.Runner
	Services Services
	Syred    Syred
	Hub      Hub
	// Ports finds out who holds the hub's port (nil: every port is free).
	Ports Ports
	// Registry is the Windows registry (HKCU); nil elsewhere.
	Registry Registry
	// LookPath finds optional desktop tools (update-desktop-database, ...), given a
	// name on PATH or an absolute path (exec.LookPath).
	LookPath func(string) (string, error)
	// PATH is setup's own PATH (Linux, macOS): the fallback for LoginPATH.
	PATH string
	// LoginPATH returns the PATH a new terminal has (the login shell's; SYR-3N286);
	// nil or "" falls back to PATH.
	LoginPATH func() string
	// Shell is the user's login shell ($SHELL), and ZDOTDIR zsh's config directory
	// ("" = home): which startup files setup writes.
	Shell, ZDOTDIR string
	pathCache      *string
	// pathEdited: a run changed a shell startup file (a new terminal sees it).
	pathEdited bool
	// Open runs `syre open` (the installed one).
	Open func(ctx context.Context) error
	// Tray is this home's tray icon process (nil: setup leaves it alone).
	Tray Tray
	// Apps are this install's open app windows, which uninstall closes (nil: none can
	// be found).
	Apps Apps
	// Procs signals processes: uninstall stops a hub or syred of the home started by
	// hand with it (nil: it leaves them alone).
	Procs running.Procs
	// Holders names the processes that have path open or as their working directory
	// (nil, or none: the OS cannot tell), for a --purge that could not remove it.
	Holders func(path string) []Holder
	// EndHolder ends a process that holds a file in a home --purge removes (nil: none
	// is ended, and the purge fails naming it).
	EndHolder func(pid int) error
	// PreviousBuild lists the processes that still run a build of syre or syred this or
	// an earlier setup replaced (nil: none can be found on this OS), one line each.
	PreviousBuild func() []string
	// ScheduleDelete removes a running executable (and then its empty dir) after this
	// process exits (Windows).
	ScheduleDelete func(exe, emptyDir string) error
	// HubSchema is the schema checksum of the hub this setup installs (its own build):
	// a refusal that build recorded for a database still unchanged stands.
	HubSchema string
	// Sleep and HubWait bound the waits for the hub and the machine (tests shrink them).
	Sleep   func(time.Duration)
	HubWait time.Duration
	// ProcessStart is a pid's start time (running.ProcessStart, which nil uses): with
	// the process records under <home>/run it tells the hub and syred processes that ran
	// before a restart from the ones that run after it.
	ProcessStart func(pid int) (string, error)

	changed map[string]bool
	// port is the hub's port, decided once per run (hubPort).
	port *HubPort
	// started is when this run began: a hub refusal recorded since is this run's hub's.
	started time.Time
	// stale are the processes this run found still on a previous build.
	stale []string
	// tracked are the processes uninstall asked to quit.
	tracked []Proc
	// removeAllFn is os.RemoveAll (tests make it fail).
	removeAllFn func(string) error
}

// step manages one thing.
type step struct {
	part   string
	kind   string // file, dir, service, registry, shortcut, command, path
	target string
	// data: kept by uninstall unless --purge.
	data bool
	// onChange: a command step that runs only when that part changed.
	onChange string
	// removeOnly: only uninstall acts on it (a part an earlier setup made optionally).
	removeOnly bool
	// quiet: not reported while ok (a leftover that is already gone).
	quiet bool
	// always: set up even when its part is not (the hub's config, which `syre open`
	// runs a hub with under --no-service too).
	always bool
	check  func(ctx context.Context) (State, string)
	apply  func(ctx context.Context) error
	remove func(ctx context.Context) error
	// preview is the content --dry-run shows ("" for none).
	preview func() string
}

func (s *Setup) printf(format string, a ...any) {
	if s.Out != nil {
		fmt.Fprintf(s.Out, format, a...)
	}
}

func (s *Setup) sleep(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (s *Setup) hubWait() time.Duration {
	if s.HubWait > 0 {
		return s.HubWait
	}
	return 60 * time.Second
}

// enabled reports whether part is set up with these options.
func (s *Setup) enabled(part string) bool {
	switch part {
	case PartHub, PartMachine, PartTray:
		return !s.Opts.NoService
	case PartLauncher:
		return !s.Opts.NoLauncher
	}
	return true
}

// HubService is the hub's logon service.
func (s *Setup) HubService() install.LogonService {
	l := s.Layout
	// serve reads <home>/hub.toml and keeps its data next to it; a non-default home
	// (--home / $SYRE_HOME) is passed on.
	argv := []string{s.Bin.Syre, "serve"}
	if !pathutil.Equal(l.ConfigDir, filepath.Join(l.Home, syrehome.DirName)) {
		argv = append(argv, "--home", l.ConfigDir)
	}
	if l.GOOS == "windows" {
		// conhost --headless discards the console: the hub writes its own log.
		argv = append(argv, "--log-file", l.HubLogPath())
	}
	name, label := install.HubServiceNames()
	def := install.LogonService{
		Name:        name,
		Label:       label,
		Description: "Syre hub",
		Argv:        argv,
		// Never the Syre home: a process's working directory keeps Windows from
		// deleting it (`syre uninstall --purge`), and the hub's children inherit it.
		WorkDir: l.Home,
		Home:    l.ConfigDir,
		// A hub that refuses its database exits with this; no restart changes that.
		TerminalExit: running.ExitRefused,
	}
	if l.GOOS == "darwin" {
		def.LogPath = l.HubLogPath()
	}
	return def
}

// hubConfig is the hub config setup writes when there is none. The database (and so
// the tokens file and secret key) is the hub's default, syre.db next to this file in
// the Syre home. listen_addr pins the port setup chose for it (SYR-X3J64), on loopback
// unless --lan (Tailscale Serve proxies to loopback, so a tailnet works without it).
func (s *Setup) hubConfig(listenAddr string) []byte {
	return []byte("# Syre hub config written by `syre setup`; edit freely, setup keeps it.\n" +
		"# The hub keeps its database, tokens file and secret key next to this file.\n" +
		"# The hub's address, chosen by `syre setup`; the CLI and `syre open` read it here.\n" +
		"# 127.0.0.1 is this machine only: use \":<port>\" for the LAN.\n" +
		"listen_addr = " + tomlQuote(listenAddr) + "\n" + s.syredHomeConfig())
}

// syredHomeConfig is the syred_home a new hub config gets: the non-default home setup
// installs this machine's syred with (Layout.SyredHome), else nothing.
func (s *Setup) syredHomeConfig() string {
	if h := s.Layout.SyredHome; h != "" {
		return syredHomeLines(h)
	}
	return ""
}

// syredHomeMissing reports whether the existing hub config at path lacks the
// syred_home a non-default home needs (one the user set is kept as it is).
func (s *Setup) syredHomeMissing(path string) bool {
	return s.Layout.SyredHome != "" && configSyredHome(path) == ""
}

func tomlQuote(v string) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// plan returns every step setup manages, in apply order.
func (s *Setup) plan() []*step {
	var steps []*step
	l := s.Layout
	if s.Bin.Managed {
		steps = append(steps, s.packageSteps()...)
	} else {
		steps = append(steps,
			s.copyStep(s.Bin.FromSyre, s.Bin.Syre),
			s.copyStep(s.Bin.FromSyred, s.Bin.Syred),
		)
		for _, extra := range s.Bin.Extra {
			steps = append(steps, s.copyStep(extra.From, extra.To))
		}
	}
	steps = append(steps, s.pathSteps()...)

	hub := s.HubService()
	steps = append(steps,
		&step{
			part: PartHub, kind: "dir", target: l.HubDir, data: true, always: true,
			check: func(context.Context) (State, string) {
				fi, err := os.Stat(l.HubDir)
				if err != nil {
					return Missing, "owner-only"
				}
				if !fi.IsDir() {
					return Warn, "not a directory"
				}
				// Something else may have made it first (the restart marker under
				// run/, before the hub's steps): on Windows it then has the parent's ACL.
				if err := install.CheckPrivate(l.HubDir); err != nil {
					return Outdated, "make it owner-only"
				}
				return OK, ""
			},
			apply: func(context.Context) error {
				if err := os.MkdirAll(l.HubDir, 0o700); err != nil {
					return err
				}
				return install.RestrictDir(l.HubDir)
			},
			// The Syre home also holds syred's state and the CLI's files: remove only
			// the hub's data here (--purge removes the rest of the home at the end).
			remove: func(context.Context) error { return s.removeHubData() },
		},
		s.hubConfigStep(),
		s.serviceStep(hub),
		s.machineStep(),
	)
	if s.Tray != nil {
		steps = append(steps, s.trayStep())
	}
	steps = append(steps, s.launcherSteps()...)
	return steps
}

// hubConfigStep writes the hub's config, or pins the port in one an earlier setup
// wrote without it. Otherwise setup keeps the file: the user may have edited it.
func (s *Setup) hubConfigStep() *step {
	path := s.Layout.HubConfigPath()
	return &step{
		part: PartHub, kind: "file", target: path, data: true, always: true,
		check: func(ctx context.Context) (State, string) {
			p, err := s.hubPort(ctx)
			if err != nil {
				return Warn, err.Error()
			}
			if _, err := os.Stat(path); err != nil {
				return Missing, "owner-only, hub on " + p.describe()
			}
			if !p.Pinned {
				return Outdated, "pin the hub's port: " + p.describe()
			}
			if s.syredHomeMissing(path) {
				return Outdated, "record this machine's syred home: " + s.Layout.SyredHome
			}
			if p.Conflict() {
				return Warn, p.describe()
			}
			return OK, ""
		},
		apply: func(ctx context.Context) error {
			p, err := s.hubPort(ctx)
			if err != nil {
				return err
			}
			if _, err := os.Stat(path); err == nil {
				var add string
				if !p.Pinned {
					if p.Port != DefaultHubPort {
						// The hub ran (or failed to) on the default port: restart it.
						s.changed[changedPort] = true
					}
					add += portLines(p.ListenAddr)
				}
				if s.syredHomeMissing(path) {
					// A running hub manages another syred until it restarts.
					s.changed[changedSyredHome] = true
					add += syredHomeLines(s.Layout.SyredHome)
				}
				if add == "" {
					return nil
				}
				return updateHubConfig(path, add)
			}
			return install.WriteSecretFile(path, s.hubConfig(p.ListenAddr))
		},
		remove: func(context.Context) error {
			return removeIfExists(path)
		},
		preview: func() string {
			p, err := s.hubPort(context.Background())
			if err != nil {
				return err.Error()
			}
			if _, err := os.Stat(path); err == nil {
				var add string
				if !p.Pinned {
					add += "listen_addr = " + tomlQuote(p.ListenAddr) + "\n"
				}
				if s.syredHomeMissing(path) {
					add += "syred_home = " + tomlQuote(s.Layout.SyredHome) + "\n"
				}
				return add
			}
			return string(s.hubConfig(p.ListenAddr))
		},
	}
}

// changedPort marks (in Setup.changed) a port pinned in an existing hub config.
const changedPort = "port"

// changedSyredHome marks (in Setup.changed) a syred_home added to an existing hub
// config.
const changedSyredHome = "syred_home"

// portLine reports the hub's port (setup, --dry-run, --status).
func (s *Setup) portLine(ctx context.Context, status bool) {
	p, err := s.hubPort(ctx)
	state, detail := OK, ""
	if err != nil {
		state, detail = Warn, err.Error()
	} else {
		detail = strconv.Itoa(p.Port) + " (" + p.describe() + ")"
		if p.Pinned && p.Conflict() {
			state = Warn
		}
	}
	if status {
		s.printf("%-9s %-8s %-8s %s\n", PartHub, state, "port", detail)
		return
	}
	verb := "use"
	if state == Warn {
		verb = "warning"
	}
	s.printf("  %-8s %-9s %-8s %s\n", verb, PartHub, "port", detail)
}

// copyStep installs a binary.
func (s *Setup) copyStep(from, to string) *step {
	return &step{
		part: PartBinaries, kind: "file", target: to,
		check: func(context.Context) (State, string) {
			if sameFile(from, to) {
				return OK, ""
			}
			want, err := release.FileSHA256(from)
			if err != nil {
				return Warn, err.Error()
			}
			have, err := release.FileSHA256(to)
			if err != nil {
				return Missing, "copy of " + from
			}
			if have != want {
				return Outdated, "copy of " + from
			}
			return OK, ""
		},
		apply: func(context.Context) error { return atomicfile.ReplaceExecutable(from, to) },
		remove: func(context.Context) error {
			err := removeIfExists(to)
			if err != nil && s.Layout.GOOS == "windows" && s.ScheduleDelete != nil {
				// The running syre.exe (the uninstall itself): delete it once we exit.
				if serr := s.ScheduleDelete(to, s.Layout.BinDir); serr == nil {
					s.printf("  %s is removed when this command exits\n", to)
					return nil
				}
			}
			return err
		},
	}
}

// serviceStep registers def, the hub, at logon. It is also outdated when the binaries
// changed in this run, or the hub that answers runs another build, so the hub restarts
// on this one. Applying it replaces the running hub: the service stops it and starts
// the new one once it has exited (install.InstallLogonService), and the step is done
// only when the hub that answers is verifiably the new process of this build
// (waitNewHub).
func (s *Setup) serviceStep(def install.LogonService) *step {
	target, _, err := s.Services.LogonServiceDefinition(def)
	if err != nil {
		target = def.Name
	}
	return &step{
		part: PartHub, kind: "service", target: target,
		check: func(ctx context.Context) (State, string) {
			st, err := s.Services.LogonServiceStatus(ctx, def)
			switch {
			case err != nil:
				return Warn, err.Error()
			case !st.Installed:
				return Missing, "start at logon"
			case !st.Current:
				return Outdated, st.Detail
			case s.changed[PartBinaries]:
				return Outdated, "restart on the new binaries"
			case s.changed[changedPort]:
				return Outdated, "restart on the new port"
			case s.changed[changedSyredHome]:
				return Outdated, "restart to manage the syred in " + s.Layout.SyredHome
			case !st.Running:
				return Outdated, "not running: " + st.Detail
			}
			if info, err := s.Hub.Info(ctx); err == nil && info.Version != s.Version {
				return Outdated, fmt.Sprintf("the hub runs %s, not this build's %s", info.Version, s.Version)
			}
			return OK, st.Detail
		},
		apply: func(ctx context.Context) error {
			// Who runs now, before the restart: the hub that answers afterwards must be
			// another process.
			olds := s.liveProcesses(s.Layout.ConfigDir, running.KindHub)
			before, _ := s.Hub.Info(ctx)
			if err := s.Services.InstallLogonService(ctx, def); err != nil {
				return err
			}
			return s.waitNewHub(ctx, olds, before.Instance)
		},
		remove: func(ctx context.Context) error { return s.Services.RemoveLogonService(ctx, def) },
		preview: func() string {
			_, content, err := s.Services.LogonServiceDefinition(def)
			if err != nil {
				return err.Error()
			}
			return string(content)
		},
	}
}

// machineStep has the hub add this machine and makes sure its syred service is
// installed, runs the installed syred, and that the daemon connected to the hub is a
// process of this build. First install, repair and upgrade take the same path: the hub
// answers (it was restarted first, when it had to be); the hub starts this machine's
// syred when it is not connected; a connected one of another build, or one still on
// the binaries this run replaced, is restarted with `syred install`, which ends it and
// waits until it is gone before it starts the new one; then setup waits until the
// hub reports the new daemon, of this build, connected.
func (s *Setup) machineStep() *step {
	target := "syred"
	if s.Syred != nil {
		if st, err := s.Syred.Status(context.Background()); err == nil && st.DefinitionPath != "" {
			target = st.DefinitionPath
		}
	}
	return &step{
		part: PartMachine, kind: "service", target: target,
		check: func(ctx context.Context) (State, string) {
			st, err := s.Syred.Status(ctx)
			if err != nil {
				return Warn, err.Error()
			}
			switch {
			case !st.Installed:
				return Missing, "`syred install` for this machine, added to the hub"
			case !st.Current:
				return Outdated, "runs another syred binary"
			case s.changed[PartBinaries]:
				return Outdated, "restart on the new binaries"
			}
			m, err := s.Hub.LocalMachine(ctx)
			switch {
			case err != nil:
				return Outdated, "the hub cannot say whether it is connected: " + err.Error()
			case !m.Registered:
				return Outdated, "not added to the hub yet"
			case !m.Online:
				return Outdated, "not connected to the hub"
			case m.Version != s.Version:
				return Outdated, fmt.Sprintf("runs syred %s, not this build's %s", orUnknown(m.Version), s.Version)
			}
			return OK, st.Detail
		},
		apply: func(ctx context.Context) error {
			if err := s.waitHub(ctx); err != nil {
				return err
			}
			// What the daemon started from here on records about its end counts.
			since := time.Now()
			m, err := s.Hub.LocalMachine(ctx)
			if err != nil {
				return err
			}
			// The daemon that runs now: one that is replaced must be gone, and the hub
			// connected to a newer one, before the machine counts as up again.
			prev := s.runningDaemon(m.WorkerID)
			if !m.Registered || !m.Online {
				// The hub installs syred for its own machine and attaches to it. It runs
				// in the desktop session, where a Windows logon task can start right
				// away (from an SSH session `schtasks /Run` of one does not).
				hubStarts, err := s.Hub.AddLocalMachine(ctx)
				if err != nil {
					return fmt.Errorf("add this machine to the hub: %w", err)
				}
				if hubStarts {
					// The hub runs `syred install` in the background with the installed
					// syred, which ends any daemon of this machine, (re)registers the
					// service and starts it. A second `syred install` alongside would end
					// the daemon the hub just started: wait for the hub's instead.
					return s.waitMachine(ctx, prev, since)
				}
				// The hub attached to a syred that runs already.
				if m, err = s.Hub.LocalMachine(ctx); err != nil {
					return err
				}
			}
			st, err := s.Syred.Status(ctx)
			if err != nil {
				return err
			}
			if st.Installed && st.Current && !s.changed[PartBinaries] && m.Online && m.Version == s.Version {
				return s.waitMachine(ctx, nil, since)
			}
			// Not registered as setup wants it, or the connected daemon still runs the old
			// binaries: `syred install` ends it, waits until it is gone, and starts the
			// installed one.
			if err := s.Syred.Install(ctx); err != nil {
				return err
			}
			return s.waitMachine(ctx, prev, since)
		},
		remove: func(ctx context.Context) error { return s.Syred.Unregister(ctx) },
	}
}

func orUnknown(v string) string {
	if v == "" {
		return "of an unknown version"
	}
	return v
}

// syredHome is the Syre home this machine's syred runs in (its process records).
func (s *Setup) syredHome() string {
	if h := s.Layout.SyredHome; h != "" {
		return h
	}
	return s.Layout.ConfigDir
}

func (s *Setup) processStart(pid int) (string, error) {
	if s.ProcessStart != nil {
		return s.ProcessStart(pid)
	}
	return running.ProcessStart(pid)
}

// liveProcesses are the running processes of kind in home (their records, whose pid
// still has the recorded start time) of the default instance: the hub, or the syred
// setup installs (`syred install --name <hostname>`), not another named one.
func (s *Setup) liveProcesses(home, kind string) []running.Entry {
	var out []running.Entry
	for _, e := range running.List(home, kind) {
		if e.Instance == "" && s.alive(e) {
			out = append(out, e)
		}
	}
	return out
}

func (s *Setup) alive(e running.Entry) bool {
	start, err := s.processStart(e.PID)
	return err == nil && start == e.Start
}

// firstAlive is the first process of olds that still runs.
func (s *Setup) firstAlive(olds []running.Entry) (running.Entry, bool) {
	for _, e := range olds {
		if s.alive(e) {
			return e, true
		}
	}
	return running.Entry{}, false
}

// newProcess is a running process of kind in home that is none of olds.
func (s *Setup) newProcess(home, kind string, olds []running.Entry) (running.Entry, bool) {
	for _, e := range s.liveProcesses(home, kind) {
		old := false
		for _, o := range olds {
			old = old || (o.PID == e.PID && o.Start == e.Start)
		}
		if !old {
			return e, true
		}
	}
	return running.Entry{}, false
}

// hubLog is where the hub's service logs.
func (s *Setup) hubLog() string {
	if s.Layout.GOOS == "linux" {
		name, _ := install.HubServiceNames()
		return "`journalctl --user -u " + name + ".service`"
	}
	return s.Layout.HubLogPath()
}

// waitNewHub waits, for at most HubWait, until the hub the service just (re)started
// answers: every hub process of olds has exited, a new hub process runs (its record),
// and the hub that answers is a new instance (not oldInstance) of this build. A hub
// that answered before the restart may keep answering for a moment after it was asked
// to stop, so an answer alone proves nothing.
func (s *Setup) waitNewHub(ctx context.Context, olds []running.Entry, oldInstance string) error {
	deadline := time.Now().Add(s.hubWait())
	for {
		// A hub that refuses its database (made by a different Syre build) never
		// answers: say why now (`syre serve` records it in the run directory).
		if why := s.hubRefusal(); why != "" {
			return fmt.Errorf("the hub refused to start: %s", why)
		}
		problem := ""
		if old, ok := s.firstAlive(olds); ok {
			problem = fmt.Sprintf("the previous hub (pid %d) is still running; end it (`syre stop`, or kill pid %d)", old.PID, old.PID)
		} else if p, ok := s.newProcess(s.Layout.ConfigDir, running.KindHub, olds); !ok {
			problem = "no new hub process has started"
		} else if info, err := s.Hub.Info(ctx); err != nil {
			problem = fmt.Sprintf("the new hub (pid %d) does not answer", p.PID)
		} else if oldInstance != "" && info.Instance == oldInstance {
			problem = "the hub that answers is still the previous one"
		} else if info.Version != s.Version {
			problem = fmt.Sprintf("the hub that answers runs %s, not this build's %s", orUnknown(info.Version), s.Version)
		} else {
			s.printf("  %-8s %-9s %-8s %s\n", "running", PartHub, "process", fmt.Sprintf("pid %d, %s", p.PID, info.Version))
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the hub did not come back on this build within %s: %s; see %s and `syre setup --status`", s.hubWait(), problem, s.hubLog())
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.sleep(250 * time.Millisecond)
	}
}

// waitHub waits for the hub to answer this CLI: healthy, and the fleet readable. A
// hub that just started answers /api/health a moment before it has recorded where its
// tokens are (local-hub.json), which the CLI needs to sign in.
func (s *Setup) waitHub(ctx context.Context) error {
	deadline := time.Now().Add(s.hubWait())
	for {
		var err error
		if !s.Hub.Healthy(ctx) {
			err = errors.New("the hub does not answer")
			// A hub that refuses its database (made by a different Syre build) never
			// answers: say why now (`syre serve` records it in the run directory).
			if why := s.hubRefusal(); why != "" {
				return fmt.Errorf("the hub refused to start: %s", why)
			}
		} else if _, err = s.Hub.LocalMachine(ctx); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			if r, ok := running.ReadRefused(s.Layout.ConfigDir, running.KindHub, ""); ok && !s.Hub.Healthy(ctx) {
				return fmt.Errorf("the hub is not ready after %s; it last refused to start: %s", s.hubWait(), r.Reason)
			}
			return fmt.Errorf("the hub is not ready after %s: %w; see %s and `syre setup --status`", s.hubWait(), err, s.hubLog())
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		s.sleep(250 * time.Millisecond)
	}
}

// hubRefusal is why the hub refused to start in this run, or refuses still: a refusal
// recorded since this run began, or one that stands for the installed build (HubSchema),
// which a hub its service starts declines on without recording it again. "" otherwise.
func (s *Setup) hubRefusal() string {
	r, ok := running.ReadRefused(s.Layout.ConfigDir, running.KindHub, "")
	if !ok || (r.At.Before(s.started) && !(r.Key == s.HubSchema && r.DataUnchanged())) {
		return ""
	}
	return r.Reason
}

// replacedDaemon is this machine's syred as it ran before setup had it replaced: its
// processes, and when the replacement began.
type replacedDaemon struct {
	// olds are the processes of its run records and the one its link state names: a
	// daemon whose run record is missing still keeps its link state up to date.
	olds []running.Entry
	at   time.Time
}

// runningDaemon is what runs as this machine's syred now (workerID: its identity, ""
// when the hub does not know it yet).
func (s *Setup) runningDaemon(workerID string) *replacedDaemon {
	r := &replacedDaemon{olds: s.liveProcesses(s.syredHome(), running.KindSyred), at: time.Now()}
	if l, ok := s.readLink(workerID); ok && l.PID > 0 {
		if start, err := s.processStart(l.PID); err == nil {
			known := false
			for _, e := range r.olds {
				known = known || (e.PID == l.PID && e.Start == start)
			}
			if !known {
				r.olds = append(r.olds, running.Entry{Record: running.Record{Kind: running.KindSyred, PID: l.PID, Start: start}})
			}
		}
	}
	return r
}

// linkState is the part of a daemon's link state (worker.LinkStatus) setup reads.
type linkState struct {
	PID   int       `json:"pid"`
	State string    `json:"state"`
	Since time.Time `json:"since"`
}

// linkPath is where the daemon with workerID keeps its link state ("" for no id).
func (s *Setup) linkPath(workerID string) string {
	if workerID == "" || strings.ContainsAny(workerID, `/\.`) {
		return ""
	}
	return filepath.Join(running.RunDir(s.syredHome()), workerID+".link.json")
}

func (s *Setup) readLink(workerID string) (linkState, bool) {
	p := s.linkPath(workerID)
	if p == "" {
		return linkState{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return linkState{}, false
	}
	var l linkState
	if json.Unmarshal(raw, &l) != nil {
		return linkState{}, false
	}
	return l, true
}

// newConnection reports whether the daemon with workerID connected to the hub since the
// replacement began, as a process that is none of the replaced ones: its link state
// says connected, since then, by a running process. "" when it did; otherwise what is
// missing.
func (s *Setup) newConnection(workerID string, prev *replacedDaemon) string {
	if workerID == "" {
		return "the hub does not say which daemon is this machine's"
	}
	l, ok := s.readLink(workerID)
	switch {
	case !ok:
		return "no link state in " + s.linkPath(workerID)
	case l.State != "connected" || l.Since.Before(prev.at):
		return fmt.Sprintf("its link state (%s) shows no connection since the restart", s.linkPath(workerID))
	}
	for _, e := range prev.olds {
		if e.PID == l.PID {
			return fmt.Sprintf("the connection is the previous daemon's (pid %d)", l.PID)
		}
	}
	if _, err := s.processStart(l.PID); err != nil {
		return fmt.Sprintf("the daemon its link state names (pid %d) is not running", l.PID)
	}
	return ""
}

// waitMachine waits, for at most HubWait, until this machine's syred is connected to
// the hub and runs this build, so setup never reports success with the machine offline
// or on the old daemon, and `syre open` right after setup finds it up instead of
// starting it a second time. prev, when setup had the running daemon replaced, is that
// daemon: each of its processes must be gone, and the connection the hub reports must
// be a newer process's (the daemon's link state), since the hub keeps reporting the old
// one connected until it has exited. Nothing here needs the new daemon's run record. A
// daemon that ends (or refuses to run) after since says why (Syred.Failure), and the wait
// stops there rather than running out.
func (s *Setup) waitMachine(ctx context.Context, prev *replacedDaemon, since time.Time) error {
	deadline := time.Now().Add(s.hubWait())
	for {
		m, err := s.Hub.LocalMachine(ctx)
		var old running.Entry
		oldRuns, stale := false, ""
		if prev != nil {
			old, oldRuns = s.firstAlive(prev.olds)
			if err == nil && !oldRuns {
				stale = s.newConnection(m.WorkerID, prev)
			}
		}
		if err == nil && m.Online && m.Version == s.Version && !oldRuns && stale == "" {
			s.printf("  %-8s %-9s %-8s %s\n", "running", PartMachine, "process", "syred "+m.Version+", connected to the hub")
			return nil
		}
		if !oldRuns && !(err == nil && m.Online) {
			if f, ok := s.Syred.Failure(since); ok {
				return s.failedError(f)
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if time.Now().After(deadline) {
			switch {
			case oldRuns:
				return fmt.Errorf("the previous syred (pid %d) is still running %s after it was replaced, holding the local socket the new one needs; end it (`syred stop`, or kill pid %d) and run `syre setup` again",
					old.PID, s.hubWait(), old.PID)
			case err == nil && m.Online && m.Version != s.Version:
				return fmt.Errorf("this machine's syred is connected to the hub but runs %s, not this build's %s; see %s and `syre status`, and run `syre setup` again",
					orUnknown(m.Version), s.Version, s.syredLog())
			case err == nil && m.Online && stale != "":
				return fmt.Errorf("the hub reports this machine's syred connected, but not as a new daemon: %s; see %s and `syre status`, and run `syre setup` again",
					stale, s.syredLog())
			}
			return s.offlineError(m.LaunchError)
		}
		s.sleep(500 * time.Millisecond)
	}
}

// syredLog is where this machine's syred logs, and its service's state when it is not
// running.
func (s *Setup) syredLog() string {
	where := "its log"
	if st, err := s.Syred.Status(context.Background()); err == nil {
		if st.LogPath != "" {
			where = st.LogPath
		}
		if !st.Running && st.Detail != "" {
			where += " (service: " + st.Detail + ")"
		}
	}
	return where
}

// failedError says that this machine's syred ended (or refused to run), why, and the end
// of its log.
func (s *Setup) failedError(f running.Failure) error {
	msg := f.Message("this machine's syred")
	if len(f.LogTail) > 0 {
		msg += "; its log ends:\n    " + strings.Join(f.LogTail, "\n    ")
	}
	return fmt.Errorf("%s\nRun `syre setup` again once it is fixed", msg)
}

// offlineError says that this machine's syred did not connect, why the hub's start of
// it failed (launchError, when it did), where to look, and what happens next.
func (s *Setup) offlineError(launchError string) error {
	why := ""
	if launchError != "" {
		why = " (the hub's start of it failed: " + launchError + ")"
	}
	return fmt.Errorf("this machine's syred did not connect to the hub within %s%s; see %s and `syre status`. "+
		"Its service keeps starting it (on Windows the scheduled task tries again every minute); run `syre setup` again once it is fixed",
		s.hubWait(), why, s.syredLog())
}

// Run is `syre setup` (and `--dry-run`).
func (s *Setup) Run(ctx context.Context) error {
	if s.Opts.Interactive && !s.Opts.DryRun {
		s.ask()
	}
	s.changed = map[string]bool{}
	s.port = nil
	s.started = time.Now()
	s.stale = nil
	if s.restartPending() {
		// An earlier run copied new binaries and stopped before the services restarted
		// on them (SYR-APH9M): restart them now.
		s.changed[PartBinaries] = true
	}
	if s.Opts.DryRun {
		s.printf("Dry run: nothing is changed. setup would:\n")
	}
	if _, err := s.hubPort(ctx); err != nil && !s.Opts.DryRun {
		return err // a hub that cannot bind is no setup
	}
	s.packageLine(false)
	s.portLine(ctx, false)
	var warnings []string
	for _, st := range s.plan() {
		if !s.enabled(st.part) && !st.always {
			continue
		}
		if st.removeOnly || (st.onChange != "" && !s.changed[st.onChange]) {
			continue
		}
		state, detail := OK, ""
		if st.check != nil {
			state, detail = st.check(ctx)
		} else {
			state = Missing
		}
		if state == Warn {
			warnings = append(warnings, fmt.Sprintf("%s: %s", st.target, detail))
		}
		if !(st.quiet && state == OK) {
			s.report(st, state, detail)
		}
		if state == OK || state == Warn {
			continue
		}
		s.changed[st.part] = true
		if s.Opts.DryRun {
			if st.preview != nil {
				s.printf("%s", indent(st.preview()))
			}
			continue
		}
		if err := st.apply(ctx); err != nil {
			return fmt.Errorf("%s %s: %w", st.part, st.target, err)
		}
		if st.part == PartBinaries {
			s.markRestartPending()
		}
	}
	if !s.Opts.DryRun {
		s.clearRestartPending()
	}
	s.pwaLines(ctx, false)
	if !s.Opts.DryRun && s.PreviousBuild != nil {
		s.stale = append(s.stale, s.PreviousBuild()...)
	}
	if s.Opts.DryRun {
		if !s.Opts.NoOpen {
			s.printf("  then run `syre open`\n")
		}
		return nil
	}
	if len(s.changed) == 0 {
		s.printf("Everything is already set up.\n")
	} else {
		s.printf("Syre is set up.\n")
	}
	if s.pathEdited {
		d := s.pathExpr(s.localBin())
		s.printf("syre is on your PATH in new terminals; in this one, run: export PATH=\"%s:$PATH\"\n", d)
	}
	for _, w := range warnings {
		s.printf("Warning: %s\n", w)
	}
	if len(s.stale) > 0 {
		s.printf("Still on a previous build (until they end; for Syre's window: close it and open Syre again):\n")
		for _, l := range s.stale {
			s.printf("  %s\n", l)
		}
	}
	if !s.Opts.NoOpen && s.Open != nil {
		if err := s.Open(ctx); err != nil {
			// Setup itself worked; a missing browser or desktop (SSH, a server) is not
			// a reason to fail it.
			// For a hub that refuses its database the desktop advice is wrong: give
			// the refusal, which carries its remedy.
			if why := s.hubRefusal(); why != "" {
				s.printf("Could not open Syre: the hub refused to start: %s\n", why)
			} else {
				s.printf("Could not open Syre (%v); run `syre open` from your desktop.\n", err)
			}
		}
	}
	return nil
}

func (s *Setup) report(st *step, state State, detail string) {
	verb := state.verb()
	if s.Opts.DryRun && state == OK {
		verb = "keep"
	}
	line := fmt.Sprintf("  %-8s %-9s %-8s %s", verb, st.part, st.kind, st.target)
	if detail != "" && state != OK {
		line += " (" + detail + ")"
	}
	s.printf("%s\n", line)
}

// Status is `syre setup --status`: every part and what state it is in.
func (s *Setup) Status(ctx context.Context) error {
	s.changed = map[string]bool{}
	s.port = nil
	s.packageLine(true)
	s.portLine(ctx, true)
	for _, st := range s.plan() {
		if st.onChange != "" || st.removeOnly {
			continue
		}
		state, detail := OK, ""
		if st.check != nil {
			state, detail = st.check(ctx)
		}
		if st.quiet && state == OK {
			continue
		}
		line := fmt.Sprintf("%-9s %-8s %-8s %s", st.part, state, st.kind, st.target)
		if detail != "" {
			line += " (" + detail + ")"
		}
		s.printf("%s\n", line)
	}
	s.pwaLines(ctx, true)
	if s.Hub.Healthy(ctx) {
		s.printf("%-9s %-8s %-8s %s\n", PartHub, "running", "process", "answers")
	} else {
		s.printf("%-9s %-8s %-8s %s\n", PartHub, "stopped", "process", "does not answer (`syre open` starts it)")
	}
	return nil
}

// Uninstall is `syre uninstall`: it removes what setup created, keeping the hub's data,
// the config and logs unless --purge. The binaries, and with --purge the home, go only
// once nothing of this install runs: after the services, it closes the app windows and
// stops the tray and any hub or syred of the home started by hand (stopProcesses). If
// one of them keeps running, it keeps the binaries and the home, and fails saying what
// runs; a purge that cannot remove the home fails saying what is left and what holds it.
func (s *Setup) Uninstall(ctx context.Context) error {
	steps := s.plan()
	// The launcher first; then the hub, before syred: a running hub restarts its
	// machine's syred. Then what runs without a service (nothing restarts the tray once
	// the hub and syred are gone), and only then the files they run or hold.
	order := []string{PartLauncher, PartHub, PartMachine, partProcesses, PartPath, PartBinaries}
	if s.Opts.DryRun {
		s.printf("Dry run: nothing is changed. uninstall would:\n")
	}
	var errs []error
	var left []string
	for _, part := range order {
		if part == partProcesses {
			left = s.stopProcesses(ctx)
			continue
		}
		if part == PartBinaries && len(left) > 0 {
			s.printf("  %-8s %-9s %-8s %s (in use)\n", "keep", PartBinaries, "dir", s.Layout.BinDir)
			continue
		}
		if part == PartMachine && s.Opts.Purge {
			if err := s.purgeMachine(ctx, part); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		errs = append(errs, s.removePart(ctx, uninstallSteps(steps, part))...)
		if part == PartLauncher {
			s.afterLauncherRemoved(ctx)
		}
	}
	if len(left) > 0 {
		kept := "the binaries"
		again := "syre uninstall"
		if s.Opts.Purge {
			kept += " and " + s.Layout.ConfigDir
			again += " --purge"
		}
		errs = append(errs, fmt.Errorf("uninstall did not finish: still running: %s. Kept %s; end those processes and run `%s` again",
			strings.Join(left, ", "), kept, again))
	} else {
		for _, d := range s.ownedDirs() {
			if s.Opts.DryRun {
				continue
			}
			_ = os.Remove(d) // only when empty
		}
		if s.Opts.Purge {
			errs = append(errs, s.purgeData()...)
		} else if !s.Opts.DryRun {
			s.printf("Kept the hub's data and the config in %s (`syre uninstall --purge` removes them).\n", s.Layout.ConfigDir)
		}
	}
	if s.Bin.Managed && !s.Opts.DryRun {
		pkg := s.Bin.Package
		msg := fmt.Sprintf("%s installed syre and syred, so they stay", pkg.Manager)
		if pkg.Remove != "" {
			msg += "; remove them with: " + pkg.Remove
		}
		s.printf("%s.\n", msg)
	}
	if !s.Opts.DryRun && len(left) == 0 && s.Hub.Healthy(ctx) {
		s.printf("A hub is still running (started by `syre open` or by hand); stop it to finish.\n")
	}
	return errors.Join(errs...)
}

// uninstallSteps is the steps of part, last planned first.
func uninstallSteps(steps []*step, part string) []*step {
	var out []*step
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].part == part {
			out = append(out, steps[i])
		}
	}
	return out
}

// purgeMachine runs `syred uninstall --all`, which removes every syred identity on
// this account with its credential and state, then the shared files; it needs the
// binary, so it runs before the binaries go.
func (s *Setup) purgeMachine(ctx context.Context, part string) error {
	s.printf("  %-8s %-9s %-8s %s\n", "purge", part, "service", "syred uninstall --all")
	if s.Opts.DryRun {
		return nil
	}
	if s.Layout.GOOS == "windows" {
		// Ending its task ends conhost; syred exits right after and only then
		// lets go of its log and spool files, which `syred uninstall` removes.
		if err := s.Syred.Unregister(ctx); err == nil {
			s.sleep(5 * time.Second)
		}
	}
	return s.Syred.Purge(ctx)
}

// removePart removes one part's steps, keeping data unless --purge and
// skipping what is already missing, and answers the removals that failed.
func (s *Setup) removePart(ctx context.Context, steps []*step) []error {
	var errs []error
	hubStopped := false
	for _, st := range steps {
		if st.part == PartHub && st.kind != "service" && !hubStopped {
			// After its service: a hub started by hand holds the hub's data.
			s.stopDaemons(ctx, running.KindHub)
			hubStopped = true
		}
		if st.onChange != "" || st.remove == nil {
			continue
		}
		if st.data && !s.Opts.Purge {
			s.printf("  %-8s %-9s %-8s %s\n", "keep", st.part, st.kind, st.target)
			continue
		}
		if st.check != nil {
			if state, _ := st.check(ctx); state == Missing {
				continue
			}
		}
		s.printf("  %-8s %-9s %-8s %s\n", "remove", st.part, st.kind, st.target)
		if s.Opts.DryRun || st.remove == nil {
			continue
		}
		if err := st.remove(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", st.part, st.target, err))
		}
		if st.part == PartHub && st.kind == "service" {
			// Its files stay open until the hub has exited.
			s.waitHubStopped(ctx)
		}
	}
	return errs
}

// purgeData removes the purge directories and answers what could not be
// removed; a directory left empty but held by another program is noted, not
// failed.
func (s *Setup) purgeData() []error {
	var errs []error
	var notes []string
	for _, d := range s.purgeDirs() {
		s.printf("  %-8s %-9s %-8s %s\n", "remove", "data", "dir", d)
		if s.Opts.DryRun {
			continue
		}
		err := s.purgeDir(d)
		if err == nil {
			continue
		}
		// Only the empty directory is left, held by a program that is not
		// Syre's: the data is gone, so the purge did its work (exit 0), and
		// says so in its own words rather than as a clean purge.
		if hs, ok := s.heldEmpty(d); ok {
			s.printf("  %-8s %-9s %-8s %s (empty; still open in another program)\n", "left", "data", "dir", d)
			notes = append(notes, heldEmptyNote(d, hs))
			continue
		}
		errs = append(errs, s.purgeError(d, err))
	}
	for _, n := range notes {
		s.printf("%s\n", n)
	}
	return errs
}

// waitHubStopped waits (bounded) for the hub to stop answering after its service was
// removed.
func (s *Setup) waitHubStopped(ctx context.Context) {
	deadline := time.Now().Add(15 * time.Second)
	for s.Hub.Healthy(ctx) && time.Now().Before(deadline) && ctx.Err() == nil {
		s.sleep(250 * time.Millisecond)
	}
}

// HubDataFiles are the hub's data files in HubDir.
var HubDataFiles = []string{"syre.db", "syre.db-wal", "syre.db-shm", "syre-tokens.json", "syre-secret.key"}

// removeHubData removes the hub's data files, retrying like removeAll.
func (s *Setup) removeHubData() error {
	var errs []error
	for _, name := range HubDataFiles {
		p := filepath.Join(s.Layout.HubDir, name)
		var err error
		for i := 0; i < 20; i++ {
			if err = removeIfExists(p); err == nil {
				break
			}
			s.sleep(500 * time.Millisecond)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ownedDirs are directories setup created that uninstall removes when empty, deepest
// first.
func (s *Setup) ownedDirs() []string {
	l := s.Layout
	switch l.GOOS {
	case "darwin":
		return []string{
			filepath.Join(l.AppDir, "Contents", "MacOS"),
			filepath.Join(l.AppDir, "Contents", "Resources"),
			filepath.Join(l.AppDir, "Contents"),
			l.AppDir,
		}
	case "windows":
		return []string{l.BinDir}
	}
	return nil
}

// purgeDirs are removed by --purge.
func (s *Setup) purgeDirs() []string {
	l := s.Layout
	var dirs []string
	if !within(l.HubDir, l.ConfigDir) {
		dirs = append(dirs, l.HubDir)
	}
	dirs = append(dirs, l.ConfigDir)
	if l.LogDir != "" && !within(l.LogDir, l.ConfigDir) {
		dirs = append(dirs, l.LogDir)
	}
	return dirs
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ask asks the --interactive questions.
func (s *Setup) ask() {
	r := bufio.NewReader(s.In)
	yes := func(q string) bool {
		s.printf("%s [Y/n] ", q)
		line, _ := r.ReadString('\n')
		a := strings.ToLower(strings.TrimSpace(line))
		return a == "" || a == "y" || a == "yes"
	}
	if !s.Opts.NoService {
		s.Opts.NoService = !yes("Start Syre when you log in?")
	}
	if !s.Opts.NoLauncher {
		s.Opts.NoLauncher = !yes("Add Syre to your applications?")
	}
	if !s.Opts.NoOpen {
		s.Opts.NoOpen = !yes("Open Syre when done?")
	}
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("      | " + line + "\n")
	}
	return b.String()
}

// fileStep manages a file with fixed content.
func (s *Setup) fileStep(part, target string, mode os.FileMode, content func() []byte, text bool) *step {
	st := &step{
		part: part, kind: "file", target: target,
		check: func(context.Context) (State, string) {
			have, err := os.ReadFile(target)
			if err != nil {
				return Missing, ""
			}
			if !bytes.Equal(have, content()) {
				return Outdated, ""
			}
			return OK, ""
		},
		apply:  func(context.Context) error { return writeAtomic(target, content(), mode) },
		remove: func(context.Context) error { return removeIfExists(target) },
	}
	if text {
		st.preview = func() string { return string(content()) }
	} else {
		st.preview = func() string { return fmt.Sprintf("(%d bytes)\n", len(content())) }
	}
	return st
}

// commandStep runs a command after part changed (best effort: a missing desktop tool
// is not an error).
func (s *Setup) commandStep(part string, name string, args ...string) *step {
	return &step{
		part: part, kind: "command", target: strings.Join(append([]string{name}, args...), " "),
		onChange: part,
		check:    func(context.Context) (State, string) { return Missing, "" },
		apply: func(ctx context.Context) error {
			s.runOptional(ctx, name, args...)
			return nil
		},
	}
}

// runOptional runs a desktop tool when it is installed, ignoring failures. LookPath
// finds it, by name on PATH or at its absolute path (lsregister), so a test that lays
// out another OS decides what is installed there, not the host's file system.
func (s *Setup) runOptional(ctx context.Context, name string, args ...string) {
	if s.LookPath == nil {
		return
	}
	exe, err := s.LookPath(name)
	if err != nil {
		return
	}
	if _, err := s.Runner.Run(ctx, "", exe, args...); err != nil {
		s.printf("  (%s failed: %v)\n", name, err)
	}
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.Write(path, data, mode)
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// restartPendingPath is the marker a run leaves when it copied new binaries, removed once
// a run finishes. A run that fails before the hub and syred restart on the new binaries
// (a launchctl error, Ctrl-C) leaves it, so the next run restarts them even though the
// binaries on disk are already current (SYR-APH9M).
func (s *Setup) restartPendingPath() string {
	return filepath.Join(running.RunDir(s.Layout.ConfigDir), "setup-restart-pending")
}

func (s *Setup) restartPending() bool {
	_, err := os.Stat(s.restartPendingPath())
	return err == nil
}

func (s *Setup) markRestartPending() {
	p := s.restartPendingPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
		_ = os.WriteFile(p, []byte("syre setup copied new binaries; the hub and syred restart on them\n"), 0o600)
	}
}

func (s *Setup) clearRestartPending() { _ = os.Remove(s.restartPendingPath()) }
