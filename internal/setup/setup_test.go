package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/tray"
)

// --- fakes ---

type fakeRunner struct {
	calls []string
	// shortcuts answers the PowerShell that reads a .lnk back.
	shortcuts map[string]Shortcut
}

func (f *fakeRunner) Run(_ context.Context, _ string, name string, args ...string) (string, error) {
	line := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	for path, sc := range f.shortcuts {
		if strings.Contains(line, readShortcutScript(path)) {
			return strings.Join([]string{sc.Target, sc.Arguments, sc.WorkDir, sc.Icon}, "\r\n") + "\r\n", nil
		}
	}
	f.calls = append(f.calls, line)
	return "", nil
}

// fakeServices keeps installed definitions in memory and renders with a real Installer.
type fakeServices struct {
	in        *install.Installer
	installed map[string][]byte
	installs  int
	removes   int
	// failNext: InstallLogonService fails this many more times (launchctl's
	// "Bootstrap failed: 5").
	failNext int
}

func (f *fakeServices) LogonServiceDefinition(d install.LogonService) (string, []byte, error) {
	return f.in.LogonServiceDefinition(d)
}

func (f *fakeServices) LogonServiceStatus(_ context.Context, d install.LogonService) (install.LogonServiceState, error) {
	path, want, err := f.in.LogonServiceDefinition(d)
	if err != nil {
		return install.LogonServiceState{}, err
	}
	have, ok := f.installed[path]
	return install.LogonServiceState{DefinitionPath: path, Installed: ok, Current: ok && bytes.Equal(have, want), Running: ok}, nil
}

func (f *fakeServices) InstallLogonService(_ context.Context, d install.LogonService) error {
	path, content, err := f.in.LogonServiceDefinition(d)
	if err != nil {
		return err
	}
	if f.failNext > 0 {
		f.failNext--
		delete(f.installed, path) // booted out, not loaded again
		return fmt.Errorf("load LaunchAgent: Bootstrap failed: 5: Input/output error")
	}
	f.installs++
	f.installed[path] = content
	return nil
}

func (f *fakeServices) RemoveLogonService(_ context.Context, d install.LogonService) error {
	path, _, _ := f.in.LogonServiceDefinition(d)
	f.removes++
	delete(f.installed, path)
	return nil
}

type fakeSyred struct {
	installed, current bool
	installs, unregs   int
	purged             bool
	// hubInstalling: the hub's background `syred install` has not finished; overlaps
	// counts installs run while it had not (they end the daemon the hub starts).
	hubInstalling bool
	overlaps      int
}

func (f *fakeSyred) Status(context.Context) (SyredStatus, error) {
	return SyredStatus{DefinitionPath: "syred.service", Installed: f.installed, Current: f.current, Running: f.installed, LogPath: "/logs/syred.log"}, nil
}
func (f *fakeSyred) Install(context.Context) error {
	if f.hubInstalling {
		f.overlaps++
	}
	f.installs++
	f.installed, f.current = true, true
	return nil
}
func (f *fakeSyred) Unregister(context.Context) error {
	f.unregs++
	f.installed, f.current = false, false
	return nil
}
func (f *fakeSyred) Purge(context.Context) error {
	f.purged = true
	f.installed, f.current = false, false
	return nil
}

type fakeHub struct {
	// unauthorized: LocalMachine fails this many more times (a hub that answers
	// /api/health before the CLI can sign in to it).
	unauthorized int
	healthy      bool
	registered   bool
	adds         int
	syred        *fakeSyred
	// attached: a syred runs already, so adding the machine only attaches to it.
	attached bool
	// offline: syred never connects.
	offline bool
}

func (f *fakeHub) Healthy(context.Context) bool { return f.healthy }
func (f *fakeHub) LocalMachine(context.Context) (bool, error) {
	if !f.healthy {
		return false, fmt.Errorf("the hub is not running")
	}
	if f.unauthorized > 0 {
		f.unauthorized--
		return false, fmt.Errorf("HTTP 401: authentication required")
	}
	return f.registered, nil
}
func (f *fakeHub) LocalMachineOnline(ctx context.Context) bool {
	if f.syred.hubInstalling {
		// The hub's background `syred install` finishes.
		f.syred.hubInstalling = false
		_ = f.syred.Install(ctx)
	}
	return f.healthy && f.registered && f.syred.installed && !f.offline
}

// AddLocalMachine answers like the hub: it attaches to a running syred, or starts one
// with `syred install` in the background (done by the next LocalMachineOnline).
func (f *fakeHub) AddLocalMachine(context.Context) (bool, error) {
	f.adds++
	f.registered = true
	if f.attached {
		return false, nil
	}
	f.syred.hubInstalling = true
	return true, nil
}

type fakeRegistry struct {
	keys map[string]map[string]any
	path string
}

func (f *fakeRegistry) Values(key string) (map[string]any, bool, error) {
	v, ok := f.keys[key]
	return v, ok, nil
}
func (f *fakeRegistry) SetValues(key string, vals map[string]any) error {
	f.keys[key] = vals
	return nil
}

// DeleteKey refuses a key that has subkeys, as RegDeleteKey does.
func (f *fakeRegistry) DeleteKey(key string) error {
	for k := range f.keys {
		if strings.HasPrefix(k, key+`\`) {
			return fmt.Errorf("delete %s: it has subkey %s", key, k)
		}
	}
	delete(f.keys, key)
	return nil
}
func (f *fakeRegistry) UserPath() (string, error)  { return f.path, nil }
func (f *fakeRegistry) SetUserPath(p string) error { f.path = p; return nil }

type fixture struct {
	s      *Setup
	out    *bytes.Buffer
	root   string
	runner *fakeRunner
	svc    *fakeServices
	syred  *fakeSyred
	hub    *fakeHub
	reg    *fakeRegistry
	opens  int
}

// newFixture builds a Setup for goos with every directory under a temp dir and fakes
// for everything outside files. The hub "starts" when its service is installed.
func newFixture(t *testing.T, goos string) *fixture {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfg := filepath.Join(home, ".syre")
	l := Layout{GOOS: goos, Home: home, ConfigDir: cfg, HubDir: cfg, LogDir: filepath.Join(cfg, "logs")}
	switch goos {
	case "linux":
		l.BinDir = filepath.Join(home, ".local", "bin")
		l.DataHome = filepath.Join(home, ".local", "share")
		l.ConfigHome = filepath.Join(home, ".config")
		l.SystemdUserDir = filepath.Join(home, ".config", "systemd", "user")
	case "darwin":
		l.AppDir = filepath.Join(home, "Applications", "Syre.app")
		l.BinDir = filepath.Join(l.AppDir, "Contents", "MacOS")
		l.LaunchAgentsDir = filepath.Join(home, "Library", "LaunchAgents")
	case "windows":
		l.BinDir = filepath.Join(home, "AppData", "Local", "Programs", "Syre")
		l.StartMenuDir = filepath.Join(home, "Start Menu", "Programs")
		l.DesktopDir = filepath.Join(home, "Desktop")
		l.SystemRoot = filepath.Join(root, "Windows")
	}
	dl := filepath.Join(root, "download")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"syre", "syred"} {
		if err := os.WriteFile(filepath.Join(dl, l.Exe(n)), []byte("binary "+n+" v1"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := ResolveBinaries(l, filepath.Join(dl, l.Exe("syre")))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root, out: &bytes.Buffer{}, runner: &fakeRunner{}, syred: &fakeSyred{},
		reg: &fakeRegistry{keys: map[string]map[string]any{}, path: `C:\Windows`}}
	unitDir := l.SystemdUserDir
	if goos == "darwin" {
		unitDir = l.LaunchAgentsDir
	}
	f.svc = &fakeServices{installed: map[string][]byte{}, in: &install.Installer{
		GOOS: goos,
		Env:  install.Env{Home: home, ConfigDir: cfg, UnitDir: unitDir, LockDir: filepath.Join(home, "locks"), UID: 501, User: "alice", UserSID: "S-1-5-21-1", SystemRoot: l.SystemRoot, PATH: "/usr/bin"},
	}}
	f.hub = &fakeHub{syred: f.syred}
	f.s = &Setup{
		Layout: l, Bin: bin, Version: "1.2.3", Out: f.out,
		Runner: f.runner, Services: f.svc, Syred: f.syred, Hub: f.hub, Registry: f.reg,
		LookPath: func(name string) (string, error) {
			if strings.HasPrefix(name, "/") { // lsregister's absolute path, on any host
				return name, nil
			}
			return "/usr/bin/" + name, nil
		},
		PATH:    "/usr/bin",
		Open:    func(context.Context) error { f.opens++; return nil },
		Sleep:   func(time.Duration) { f.hub.healthy = len(f.svc.installed) > 0 },
		HubWait: 50 * time.Millisecond,
	}
	return f
}

// files lists every file under root, relative.
func (f *fixture) files(t *testing.T) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(f.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, _ := filepath.Rel(f.root, p)
			if !strings.HasPrefix(rel, "download") {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (f *fixture) run(t *testing.T) string {
	t.Helper()
	f.out.Reset()
	if err := f.s.Run(context.Background()); err != nil {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
	return f.out.String()
}

// unitArg is s as a systemd unit quotes an argument. The fixtures' paths are the
// host's, so on Windows they hold backslashes, which the unit escapes.
func unitArg(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}

func contains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("missing %q in:\n%s", w, s)
		}
	}
}

// --- tests ---

func TestDryRunListsEverythingAndChangesNothing(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFixture(t, goos)
			f.s.Opts.DryRun = true
			out := f.run(t)
			if files := f.files(t); len(files) != 0 {
				t.Fatalf("dry run wrote %v", files)
			}
			if f.svc.installs != 0 || f.syred.installs != 0 || f.hub.adds != 0 || f.opens != 0 || len(f.reg.keys) != 0 || len(f.runner.calls) != 0 {
				t.Fatalf("dry run changed something: svc=%d syred=%d adds=%d opens=%d reg=%v calls=%v", f.svc.installs, f.syred.installs, f.hub.adds, f.opens, f.reg.keys, f.runner.calls)
			}
			l := f.s.Layout
			contains(t, out, "Dry run",
				"create   binaries  file     "+f.s.Bin.Syre,
				"create   binaries  file     "+f.s.Bin.Syred,
				"create   hub       dir      "+l.HubDir,
				"use      hub       port     8420 (http://127.0.0.1:8420)",
				"create   hub       file     "+l.HubConfigPath(),
				`listen_addr = "127.0.0.1:8420"`,
				"create   hub       service  ",
				"create   machine   service  ",
				"then run `syre open`")
			switch goos {
			case "linux":
				contains(t, out,
					filepath.Join(l.SystemdUserDir, "syre-hub.service"),
					"ExecStart="+unitArg(f.s.Bin.Syre)+" \"serve\"\n",
					"warning  path",
					filepath.Join(l.DataHome, "applications", "syre.desktop"),
					"Exec="+desktopQuote(f.s.Bin.Syre)+" app",
					filepath.Join(l.DataHome, "icons", "hicolor", "48x48", "apps", "syre.png"),
					filepath.Join(l.DataHome, "icons", "hicolor", "scalable", "apps", "syre.svg"),
					"command  update-desktop-database",
					"command  gtk-update-icon-cache -f -t")
			case "darwin":
				contains(t, out,
					filepath.Join(l.LaunchAgentsDir, "dev.syre.hub.plist"),
					"<string>dev.syre.hub</string>",
					filepath.Join(l.AppDir, "Contents", "Info.plist"),
					"<string>"+BundleID+"</string>",
					filepath.Join(l.AppDir, "Contents", "Resources", "Syre.icns"),
					filepath.Join(l.AppDir, "Contents", "MacOS", MacLauncherName),
					"<string>syre</string>",
					"lsregister -f "+l.AppDir)
			case "windows":
				contains(t, out,
					`\syre-hub`,
					"<LogonType>InteractiveToken</LogonType>",
					"--log-file",
					`create   path      registry HKCU\Environment\Path += `+l.BinDir,
					filepath.Join(l.StartMenuDir, "Syre.lnk"),
					"Arguments: --headless "+windowsQuote(f.s.Bin.Syre)+" app\n",
					`registry HKCU\`+UninstallKey,
					fmt.Sprintf("UninstallString = %q", windowsQuote(f.s.Bin.Syre)+" uninstall"),
					"NoModify = dword:1")
			}
		})
	}
}

func TestSetupInstallsThenIsANoOp(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFixture(t, goos)
			f.run(t)
			l := f.s.Layout
			for _, p := range []string{f.s.Bin.Syre, f.s.Bin.Syred, l.HubConfigPath()} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("not created: %s", p)
				}
			}
			// Owner-only on the host: setup restricts them with the host's mechanism.
			if fi, err := os.Stat(l.HubDir); err != nil || !fi.IsDir() {
				t.Errorf("hub dir: %v %v", fi, err)
			} else if err := install.CheckPrivate(l.HubDir); err != nil {
				t.Errorf("hub dir: %v", err)
			}
			if err := install.CheckPrivate(l.HubConfigPath()); err != nil {
				t.Errorf("hub config: %v", err)
			}
			if f.svc.installs != 1 || f.hub.adds != 1 || f.syred.installs != 1 || f.opens != 1 {
				t.Fatalf("first run: svc=%d adds=%d syred=%d opens=%d", f.svc.installs, f.hub.adds, f.syred.installs, f.opens)
			}
			switch goos {
			case "linux":
				desk, err := os.ReadFile(filepath.Join(l.DataHome, "applications", "syre.desktop"))
				if err != nil || !strings.Contains(string(desk), "Exec="+desktopQuote(f.s.Bin.Syre)+" app") || !strings.Contains(string(desk), "Terminal=false") {
					t.Errorf("desktop entry: %v\n%s", err, desk)
				}
				contains(t, strings.Join(f.runner.calls, "\n"), "update-desktop-database", "gtk-update-icon-cache")
			case "darwin":
				// A Windows host has no executable bit to check.
				if fi, err := os.Stat(filepath.Join(l.AppDir, "Contents", "MacOS", MacLauncherName)); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0) {
					t.Errorf("launcher not executable: %v", err)
				}
				contains(t, strings.Join(f.runner.calls, "\n"), "lsregister -f "+l.AppDir)
			case "windows":
				if _, ok := f.reg.keys[UninstallKey]; !ok {
					t.Error("no Apps & features entry")
				}
				if !onPath("windows", f.reg.path, l.BinDir) {
					t.Errorf("Path not updated: %q", f.reg.path)
				}
				// The Start menu shortcut runs the desktop app, under the app's
				// AppUserModelID.
				contains(t, strings.Join(f.runner.calls, "\n"), "CreateShortcut", "conhost.exe", "Syre.lnk",
					"$s.Arguments='--headless "+windowsQuote(f.s.Bin.Syre)+" app'",
					"[SyreLnk]::SetAppID(", "'Syre.Syre')")
			}

			// Second run: nothing to do.
			f.runner.calls = nil
			if goos == "windows" {
				// The fake runner did not write the .lnk: stand one in, and answer
				// the PowerShell that reads it back.
				lnk := filepath.Join(l.StartMenuDir, "Syre.lnk")
				_ = os.MkdirAll(l.StartMenuDir, 0o755)
				_ = os.WriteFile(lnk, []byte("lnk"), 0o644)
				f.runner.shortcuts = map[string]Shortcut{lnk: f.s.syreShortcut(lnk)}
			}
			out := f.run(t)
			contains(t, out, "Everything is already set up.")
			if len(f.runner.calls) != 0 {
				t.Errorf("second run ran %v", f.runner.calls)
			}
			if f.svc.installs != 1 || f.hub.adds != 1 || f.syred.installs != 1 || f.opens != 2 {
				t.Fatalf("second run changed services: svc=%d adds=%d syred=%d\n%s", f.svc.installs, f.hub.adds, f.syred.installs, out)
			}
			if strings.Contains(out, "create ") || strings.Contains(out, "update ") {
				t.Errorf("second run applied steps:\n%s", out)
			}
		})
	}
}

func TestSetupRepairsARemovedPart(t *testing.T) {
	f := newFixture(t, "linux")
	f.run(t)
	l := f.s.Layout
	desktop := filepath.Join(l.DataHome, "applications", "syre.desktop")
	icon := filepath.Join(l.DataHome, "icons", "hicolor", "128x128", "apps", "syre.png")
	_ = os.Remove(desktop)
	_ = os.Remove(icon)
	f.syred.installed = false // someone removed the syred unit
	delete(f.svc.installed, filepath.Join(l.SystemdUserDir, "syre-hub.service"))
	f.runner.calls = nil

	out := f.run(t)
	contains(t, out, "create   launcher  file     "+desktop, "create   launcher  file     "+icon,
		"create   hub       service", "create   machine   service")
	if strings.Contains(out, "binaries  file") && strings.Contains(out, "create   binaries") {
		t.Errorf("repaired binaries that were fine:\n%s", out)
	}
	for _, p := range []string{desktop, icon} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("not repaired: %s", p)
		}
	}
	// syred is offline: the hub is asked again, and its `syred install` restores the unit.
	if f.svc.installs != 2 || f.syred.installs != 2 || f.hub.adds != 2 {
		t.Errorf("repair: svc=%d syred=%d adds=%d", f.svc.installs, f.syred.installs, f.hub.adds)
	}
}

func TestSetupUpgradesBinariesAndRestartsServices(t *testing.T) {
	f := newFixture(t, "linux")
	f.run(t)
	if err := os.WriteFile(f.s.Bin.FromSyre, []byte("binary syre v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := f.run(t)
	contains(t, out, "update   binaries  file     "+f.s.Bin.Syre, "restart on the new binaries")
	if b, _ := os.ReadFile(f.s.Bin.Syre); string(b) != "binary syre v2" {
		t.Errorf("not upgraded: %q", b)
	}
	if f.svc.installs != 2 || f.syred.installs != 2 {
		t.Errorf("services not restarted: svc=%d syred=%d", f.svc.installs, f.syred.installs)
	}
}

func TestSetupRestartsSyredAfterARunThatStoppedAtTheHub(t *testing.T) {
	// SYR-APH9M: a run copies new binaries, then the hub fails to load. The next run
	// finds the binaries current, but syred still runs the old ones: it restarts it.
	f := newFixture(t, "linux")
	f.run(t)
	if err := os.WriteFile(f.s.Bin.FromSyre, []byte("binary syre v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.svc.failNext = 1
	f.out.Reset()
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "Bootstrap failed") {
		t.Fatalf("first run: %v\n%s", err, f.out)
	}
	if f.syred.installs != 1 {
		t.Fatalf("syred restarted before the hub was back: %d", f.syred.installs)
	}
	if _, err := os.Stat(f.s.restartPendingPath()); err != nil {
		t.Fatalf("no restart-pending marker: %v", err)
	}
	out := f.run(t)
	contains(t, out, "restart on the new binaries")
	if f.syred.installs != 2 {
		t.Errorf("syred not restarted on the second run: %d\n%s", f.syred.installs, out)
	}
	if _, err := os.Stat(f.s.restartPendingPath()); !os.IsNotExist(err) {
		t.Errorf("marker left after a finished run: %v", err)
	}
	// A third run has nothing to restart.
	out = f.run(t)
	contains(t, out, "Everything is already set up.")
	if f.syred.installs != 2 {
		t.Errorf("restarted again: %d", f.syred.installs)
	}
}

func TestSetupWaitsUntilTheHubAcceptsTheCLI(t *testing.T) {
	f := newFixture(t, "windows")
	f.hub.unauthorized = 3
	f.s.HubWait = time.Second
	f.run(t)
	if f.hub.unauthorized != 0 || f.hub.adds != 1 || !f.syred.installed {
		t.Fatalf("unauthorized=%d adds=%d syred=%v", f.hub.unauthorized, f.hub.adds, f.syred.installed)
	}
}

// A hub that refuses its database (made by a different Syre build) never answers: setup
// says why at once instead of waiting out the hub and reporting a timeout. A refusal
// from before this run is not taken for this run's hub.
func TestSetupSaysWhyTheHubRefusedToStart(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.HubWait = time.Hour // never reached: the refusal ends the wait
	reason := "/h/.syre/syre.db: this database was made by a different Syre build; delete your Syre home and re-run `syre setup`"
	if err := running.MarkRefused(f.s.Layout.ConfigDir, running.KindHub, "", running.Refused{Cause: running.RefusedSchema, Reason: "stale", Key: "", Data: ""}); err != nil {
		t.Fatal(err)
	}
	marked := false
	f.s.Sleep = func(time.Duration) {
		if !marked { // the service's hub starts and refuses
			marked = true
			if err := running.MarkRefused(f.s.Layout.ConfigDir, running.KindHub, "", running.Refused{Cause: running.RefusedSchema, Reason: reason, Key: "", Data: ""}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The stale refusal predates the run: give the clock a tick so they differ.
	time.Sleep(10 * time.Millisecond)
	err := f.s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the hub refused to start: "+reason) {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
}

// A refusal recorded before this run still stands when the same build refused the same,
// unchanged database: the hub the service starts declines without recording it again
// (the Windows task's keep-alive), so setup reports the standing refusal at once.
func TestSetupSaysWhyTheHubStillRefuses(t *testing.T) {
	f := newFixture(t, "windows")
	f.s.HubWait = time.Hour // never reached: the refusal ends the wait
	f.s.HubSchema = "schema-1"
	db := filepath.Join(f.s.Layout.HubDir, "syre.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, []byte("old database"), 0o600); err != nil {
		t.Fatal(err)
	}
	reason := db + ": this database was made by a different Syre build; delete your Syre home and re-run `syre setup`"
	if err := running.MarkRefused(f.s.Layout.ConfigDir, running.KindHub, "", running.Refused{Cause: running.RefusedSchema, Reason: reason, Key: "schema-1", Data: db}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	err := f.s.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the hub refused to start: "+reason) {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
}

// When `syre open` fails because the hub refuses its database, setup gives the refusal,
// whose remedy is to delete the home and set up again, not the advice to open Syre from
// a desktop; any other failure keeps that advice.
func TestSetupOpenFailureAfterARefusal(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Opts = Options{NoService: true, NoLauncher: true}
	reason := "/h/.syre/syre.db: this database was made by a different Syre build; delete your Syre home and re-run `syre setup`"
	f.s.Open = func(context.Context) error {
		if err := running.MarkRefused(f.s.Layout.ConfigDir, running.KindHub, "", running.Refused{Cause: running.RefusedSchema, Reason: reason, Key: "", Data: ""}); err != nil {
			t.Fatal(err)
		}
		return errors.New("exit status 78")
	}
	if err := f.s.Run(context.Background()); err != nil {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
	out := f.out.String()
	if !strings.Contains(out, "Could not open Syre: the hub refused to start: "+reason+"\n") || strings.Contains(out, "from your desktop") {
		t.Fatalf("setup output:\n%s", out)
	}

	running.ClearRefused(f.s.Layout.ConfigDir, running.KindHub, "")
	f.out.Reset()
	f.s.Open = func(context.Context) error { return errors.New("no display") }
	if err := f.s.Run(context.Background()); err != nil {
		t.Fatalf("setup: %v\n%s", err, f.out)
	}
	if out := f.out.String(); !strings.Contains(out, "Could not open Syre (no display); run `syre open` from your desktop.") {
		t.Fatalf("setup output:\n%s", out)
	}
}

func TestSetupLeavesTheHubsSyredInstallAlone(t *testing.T) {
	// A new hub (empty home) on a machine whose syred task is still registered from an
	// earlier install: the hub's background `syred install` restarts syred on the new
	// binaries. A second install from setup alongside it ended the daemon the hub had
	// just started while that one still held the socket, so both exited and the machine
	// stayed offline until the task's every-minute keep-alive.
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFixture(t, goos)
			f.syred.installed, f.syred.current = true, true
			out := f.run(t)
			contains(t, out, "restart on the new binaries")
			if f.syred.overlaps != 0 {
				t.Fatalf("setup ran `syred install` while the hub's was running (%d)\n%s", f.syred.overlaps, out)
			}
			if f.hub.adds != 1 || f.syred.installs != 1 || !f.hub.LocalMachineOnline(context.Background()) {
				t.Fatalf("adds=%d installs=%d online=%v\n%s", f.hub.adds, f.syred.installs, f.hub.LocalMachineOnline(context.Background()), out)
			}
		})
	}
}

func TestSetupRestartsASyredTheHubOnlyAttached(t *testing.T) {
	// The hub attached to a syred that already ran (the old binaries): setup restarts it.
	f := newFixture(t, "windows")
	f.syred.installed, f.syred.current = true, true
	f.hub.attached = true
	out := f.run(t)
	if f.hub.adds != 1 || f.syred.installs != 1 || f.syred.overlaps != 0 {
		t.Fatalf("adds=%d installs=%d overlaps=%d\n%s", f.hub.adds, f.syred.installs, f.syred.overlaps, out)
	}
}

func TestSetupFailsWhenSyredDoesNotConnect(t *testing.T) {
	f := newFixture(t, "windows")
	f.hub.offline = true
	f.out.Reset()
	err := f.s.Run(context.Background())
	if err == nil {
		t.Fatalf("setup succeeded with this machine offline:\n%s", f.out)
	}
	for _, want := range []string{"did not connect to the hub within", "/logs/syred.log", "`syre status`", "every minute", "`syre setup` again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(f.out.String(), "Syre is set up.") {
		t.Errorf("reported success:\n%s", f.out)
	}
}

func TestSetupFlags(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Opts = Options{NoService: true, NoLauncher: true, NoOpen: true}
	out := f.run(t)
	if f.svc.installs != 0 || f.syred.installs != 0 || f.opens != 0 {
		t.Errorf("--no-service/--no-open ignored: %d %d %d", f.svc.installs, f.syred.installs, f.opens)
	}
	if strings.Contains(out, "launcher") || strings.Contains(out, "hub       service") || strings.Contains(out, "machine") {
		t.Errorf("unexpected parts:\n%s", out)
	}
	// `syre open` starts the hub on demand: with the config, so on setup's port.
	if addr, ok := configListenAddr(f.s.Layout.HubConfigPath()); !ok || addr != "127.0.0.1:8420" {
		t.Errorf("hub config not written under --no-service: %q %v", addr, ok)
	}
	if _, err := os.Stat(f.s.Bin.Syre); err != nil {
		t.Error("binaries not installed")
	}
}

func TestSetupInteractive(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Opts.Interactive = true
	f.s.In = strings.NewReader("n\ny\nno\n")
	out := f.run(t)
	contains(t, out, "Start Syre when you log in? [Y/n]", "Open Syre when done?")
	if f.svc.installs != 0 || f.opens != 0 {
		t.Errorf("answers ignored: svc=%d opens=%d", f.svc.installs, f.opens)
	}
	if _, err := os.Stat(f.s.DesktopEntryPath()); err != nil {
		t.Error("launcher not installed after yes")
	}
}

func TestUninstallKeepsDataUnlessPurge(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f := newFixture(t, goos)
			f.s.Opts.DesktopShortcut = true
			f.run(t)
			l := f.s.Layout
			if goos == "windows" {
				for _, d := range []string{l.StartMenuDir, l.DesktopDir} {
					_ = os.MkdirAll(d, 0o755)
					_ = os.WriteFile(filepath.Join(d, "Syre.lnk"), []byte("lnk"), 0o644)
				}
			}
			_ = os.WriteFile(filepath.Join(l.HubDir, "syre.db"), []byte("data"), 0o600)

			// Dry run first: lists, removes nothing.
			f.s.Opts = Options{DryRun: true}
			before := f.files(t)
			f.out.Reset()
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			contains(t, f.out.String(), "remove   binaries  file     "+f.s.Bin.Syre, "keep     hub       dir      "+l.HubDir)
			if after := f.files(t); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("dry-run uninstall changed files")
			}

			f.s.Opts = Options{}
			f.out.Reset()
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatalf("uninstall: %v\n%s", err, f.out)
			}
			left := f.files(t)
			want := []string{
				"home/.syre/hub.toml",
				"home/.syre/syre.db",
			}
			if strings.Join(left, "\n") != strings.Join(want, "\n") {
				t.Errorf("uninstall left:\n%s\nwant:\n%s\n%s", strings.Join(left, "\n"), strings.Join(want, "\n"), f.out)
			}
			if len(f.svc.installed) != 0 || f.syred.installed || f.syred.unregs != 1 {
				t.Errorf("services left: %v syred=%v", f.svc.installed, f.syred.installed)
			}
			if goos == "darwin" {
				if _, err := os.Stat(l.AppDir); err == nil {
					t.Error("Syre.app left behind")
				}
				contains(t, strings.Join(f.runner.calls, "\n"), "lsregister -u "+l.AppDir)
			}
			if goos == "windows" {
				if len(f.reg.keys) != 0 || onPath("windows", f.reg.path, l.BinDir) || f.reg.path != `C:\Windows` {
					t.Errorf("registry left: %v path=%q", f.reg.keys, f.reg.path)
				}
			}

			// A new setup after uninstall picks the data up again; then purge.
			f.run(t)
			f.s.Opts = Options{Purge: true}
			f.out.Reset()
			if err := f.s.Uninstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			if left := f.files(t); len(left) != 0 {
				t.Errorf("purge left %v", left)
			}
			if !f.syred.purged {
				t.Error("purge did not run syred uninstall")
			}
		})
	}
}

func TestStatusReportsEachPart(t *testing.T) {
	f := newFixture(t, "linux")
	f.run(t)
	_ = os.Remove(f.s.DesktopEntryPath())
	f.out.Reset()
	if err := f.s.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := f.out.String()
	contains(t, out, "binaries  ok       file     "+f.s.Bin.Syre, "hub       ok       service", "machine   ok       service",
		"launcher  missing  file     "+f.s.DesktopEntryPath(), "hub       running  process",
		"hub       ok       port     8420 (http://127.0.0.1:8420)")
	if strings.Contains(out, "command") {
		t.Errorf("status lists commands:\n%s", out)
	}
}

func TestResolveBinariesNeedsSyred(t *testing.T) {
	// The error names where it looked: next to the real syre, symlinks resolved (the
	// temp dir may be under one, as on macOS: /var -> /private/var).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(dir, "syre")
	_ = os.WriteFile(self, nil, 0o755)
	if _, err := ResolveBinaries(Layout{GOOS: "linux", BinDir: "/x"}, self); err == nil || !strings.Contains(err.Error(), "syred not found next to "+self) {
		t.Fatalf("err = %v", err)
	}
	old := DetectManaged
	defer func() { DetectManaged = old }()
	DetectManaged = func(Layout, string) (Binaries, bool) {
		return Binaries{Syre: "/opt/homebrew/bin/syre", Syred: "/opt/homebrew/bin/syred"}, true
	}
	b, err := ResolveBinaries(Layout{GOOS: "linux", BinDir: "/x"}, self)
	if err != nil || !b.Managed || b.Syre != "/opt/homebrew/bin/syre" {
		t.Fatalf("managed: %+v %v", b, err)
	}
}

func TestManagedInstallCopiesNothing(t *testing.T) {
	f := newFixture(t, "linux")
	f.s.Bin = Binaries{Syre: "/opt/syre/bin/syre", Syred: "/opt/syre/bin/syred", Managed: true}
	f.s.Opts.DryRun = true
	out := f.run(t)
	if strings.Contains(out, "binaries  file") || strings.Contains(out, "copy of") {
		t.Errorf("managed install copies binaries:\n%s", out)
	}
	contains(t, out, "Exec=/opt/syre/bin/syre app", `ExecStart="/opt/syre/bin/syre" "serve"`)
}

func TestDesktopQuote(t *testing.T) {
	cases := map[string]string{
		"/home/a/.local/bin/syre":   "/home/a/.local/bin/syre",
		"/home/a b/bin/syre":        `"/home/a b/bin/syre"`,
		`/home/a"b/syre`:            `"/home/a\\"b/syre"`,
		"/home/100%/syre":           `"/home/100%%/syre"`,
		"/home/$x/syre":             `"/home/\\$x/syre"`,
		`/home/back\slash dir/syre`: `"/home/back\\\\slash dir/syre"`,
	}
	for in, want := range cases {
		if got := desktopQuote(in); got != want {
			t.Errorf("desktopQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestICNSAndICO(t *testing.T) {
	icns := ICNS()
	if string(icns[:4]) != "icns" || int(binary.BigEndian.Uint32(icns[4:8])) != len(icns) {
		t.Fatalf("icns header")
	}
	var types []string
	for off := 8; off < len(icns); {
		types = append(types, string(icns[off:off+4]))
		n := int(binary.BigEndian.Uint32(icns[off+4 : off+8]))
		if !bytes.HasPrefix(icns[off+8:], []byte("\x89PNG")) {
			t.Fatalf("element %s is not a PNG", types[len(types)-1])
		}
		off += n
	}
	if len(types) != len(icnsTypes) {
		t.Fatalf("icns elements %v", types)
	}

	ico := ICO()
	if binary.LittleEndian.Uint16(ico[2:4]) != 1 || int(binary.LittleEndian.Uint16(ico[4:6])) != len(icoSizes) {
		t.Fatal("ico header")
	}
	for i := range icoSizes {
		e := ico[6+16*i:]
		size, off := binary.LittleEndian.Uint32(e[8:12]), binary.LittleEndian.Uint32(e[12:16])
		if int(off+size) > len(ico) || !bytes.HasPrefix(ico[off:], []byte("\x89PNG")) {
			t.Fatalf("ico entry %d", i)
		}
	}
}

func TestOnPath(t *testing.T) {
	if !onPath("windows", `C:\Windows;C:\Users\A\AppData\Local\Programs\Syre\`, `c:\users\a\appdata\local\programs\syre`) {
		t.Error("windows path match")
	}
	if onPath("linux", "/usr/bin:/bin", "/home/a/.local/bin") {
		t.Error("linux false match")
	}
}

func TestTrayKnowsSyreAppBundleID(t *testing.T) {
	if tray.AppBundleID != BundleID {
		t.Errorf("tray.AppBundleID %q, setup.BundleID %q", tray.AppBundleID, BundleID)
	}
}
