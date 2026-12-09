package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/pkgmgr"
	"github.com/BryanSant/syre/internal/shellquote"
)

// The package fixtures lay the package manager's files out under root/download (which
// fixture.files ignores) and detect them with internal/pkgmgr as setup does.

func writeBins(t *testing.T, l Layout, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"syre", "syred"} {
		if err := os.WriteFile(filepath.Join(dir, l.Exe(n)), []byte(content+" "+n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// managedFixture is a fixture whose syre a package manager installed. kind is
// "dpkg" (with a packaged .desktop file), "pacman-nodesktop", "homebrew", "mise" or
// "winget".
func managedFixture(t *testing.T, goos, kind string) (*fixture, pkgmgr.Env) {
	t.Helper()
	f := newFixture(t, goos)
	l := f.s.Layout
	pkg := filepath.Join(f.root, "download", "pkg")
	e := pkgmgr.Env{GOOS: goos, Home: l.Home, Getenv: func(string) string { return "" }}
	var self string
	switch kind {
	case "dpkg", "pacman-nodesktop":
		e.SystemBinDir = filepath.Join(pkg, "usr", "bin")
		e.SystemAppsDir = filepath.Join(pkg, "usr", "share", "applications")
		writeBins(t, l, e.SystemBinDir, "pkg v1")
		if kind == "dpkg" {
			_ = os.MkdirAll(e.SystemAppsDir, 0o755)
			_ = os.WriteFile(filepath.Join(e.SystemAppsDir, "syre.desktop"), PackageDesktopEntry(), 0o644)
		}
		owner := strings.TrimSuffix(kind, "-nodesktop")
		if owner == "dpkg" {
			owner = "dpkg-query"
		}
		e.LookPath = func(n string) (string, error) { return "/usr/bin/" + n, nil }
		e.Run = func(name string, _ ...string) error {
			if filepath.Base(name) == owner {
				return nil
			}
			return errors.New("not owned")
		}
		self = filepath.Join(e.SystemBinDir, "syre")
	case "homebrew":
		prefix := filepath.Join(pkg, "opt", "homebrew")
		ver := filepath.Join(prefix, "Caskroom", "syre", "1.0.0")
		writeBins(t, l, ver, "brew v1")
		// The cask's links (copies here: the content is what matters).
		writeBins(t, l, filepath.Join(prefix, "bin"), "brew v1")
		self = filepath.Join(ver, "syre")
	case "mise":
		data := filepath.Join(pkg, "mise")
		e.Getenv = func(k string) string {
			if k == "MISE_DATA_DIR" {
				return data
			}
			return ""
		}
		ver := filepath.Join(data, "installs", "github-bryansant-syre", "1.0.0")
		writeBins(t, l, ver, "mise v1")
		writeBins(t, l, filepath.Join(data, "shims"), "mise shim")
		self = filepath.Join(ver, "syre")
	case "winget":
		local := filepath.Join(pkg, "AppData", "Local")
		ver := filepath.Join(local, "Microsoft", "WinGet", "Packages", "Syre.Syre_Microsoft.Winget.Source_8wekyb3d8bbwe")
		writeBins(t, l, ver, "winget v1")
		writeBins(t, l, filepath.Join(local, "Microsoft", "WinGet", "Links"), "winget v1")
		self = filepath.Join(ver, "syre.exe")
	}
	bin, ok := FromPackage(e, self)
	if !ok {
		t.Fatalf("%s not detected at %s", kind, self)
	}
	f.s.Bin = bin
	return f, e
}

func TestSystemPackageSetup(t *testing.T) {
	f, e := managedFixture(t, "linux", "dpkg")
	l := f.s.Layout
	syre := filepath.Join(e.SystemBinDir, "syre")

	// Dry run and status say what was detected.
	f.s.Opts.DryRun = true
	out := f.run(t)
	contains(t, out, "use      binaries  package  dpkg: "+syre+", "+filepath.Join(e.SystemBinDir, "syred")+" (not copied); launcher "+filepath.Join(e.SystemAppsDir, "syre.desktop"))
	f.s.Opts.DryRun = false
	f.out.Reset()
	_ = f.s.Status(context.Background())
	contains(t, f.out.String(), "binaries  ok       package  dpkg: "+syre)

	out = f.run(t)
	if _, err := os.Stat(filepath.Join(l.BinDir, "syre")); err == nil {
		t.Error("copied syre into ~/.local/bin")
	}
	if _, err := os.Stat(f.s.DesktopEntryPath()); err == nil {
		t.Error("made a second launcher beside the package's")
	}
	for _, p := range f.files(t) {
		if strings.Contains(p, "icons") || strings.Contains(p, "applications") || strings.Contains(p, ".local/bin") {
			t.Errorf("setup wrote %s", p)
		}
	}
	unit := string(f.svc.installed[filepath.Join(l.SystemdUserDir, "syre-hub.service")])
	contains(t, unit, "ExecStart="+unitArg(syre)+` "serve"`)
	if f.svc.installs != 1 || f.syred.installs != 1 || f.hub.adds != 1 {
		t.Fatalf("svc=%d syred=%d adds=%d\n%s", f.svc.installs, f.syred.installs, f.hub.adds, out)
	}
	if _, err := os.Stat(l.PackageStampPath()); err != nil {
		t.Errorf("no package stamp: %v", err)
	}

	contains(t, f.run(t), "Everything is already set up.")
	if f.svc.installs != 1 || f.syred.installs != 1 {
		t.Fatalf("second run restarted services")
	}

	// apt upgrade replaced the binaries: the next setup restarts both services.
	writeBins(t, l, e.SystemBinDir, "pkg v2")
	out = f.run(t)
	contains(t, out, "update   binaries  package  "+syre+" (dpkg upgraded it", "restart on the new binaries")
	if f.svc.installs != 2 || f.syred.installs != 2 {
		t.Errorf("not restarted after the upgrade: svc=%d syred=%d\n%s", f.svc.installs, f.syred.installs, out)
	}

	// Uninstall leaves the package's files and says how to remove them.
	f.out.Reset()
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	contains(t, f.out.String(), "dpkg installed syre and syred, so they stay; remove them with: sudo apt remove syre")
	if _, err := os.Stat(syre); err != nil {
		t.Error("uninstall removed the package's syre")
	}
	if _, err := os.Stat(l.PackageStampPath()); err == nil {
		t.Error("uninstall left the package stamp")
	}
}

func TestPackageReplacesAnEarlierSetup(t *testing.T) {
	// install.sh's setup first, then the package.
	f := newFixture(t, "linux")
	f.run(t)
	l := f.s.Layout
	if _, err := os.Stat(f.s.DesktopEntryPath()); err != nil {
		t.Fatal(err)
	}
	g, e := managedFixture(t, "linux", "dpkg")
	g.s.Layout = l
	g.svc, g.syred, g.hub, g.procs = f.svc, f.syred, f.hub, f.procs
	g.s.Services, g.s.Syred, g.s.Hub = f.svc, f.syred, f.hub
	g.s.Runner, g.runner = f.runner, f.runner
	f.runner.calls = nil

	out := g.run(t)
	contains(t, out, "update   binaries  file     "+filepath.Join(l.BinDir, "syre")+" (remove: an earlier copy",
		"update   launcher  file     "+f.s.DesktopEntryPath()+" (remove: the package's",
		"update   hub       service")
	for _, p := range append([]string{filepath.Join(l.BinDir, "syre"), filepath.Join(l.BinDir, "syred"), f.s.DesktopEntryPath()}, f.s.iconPaths()...) {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("left %s", p)
		}
	}
	contains(t, strings.Join(f.runner.calls, "\n"), "update-desktop-database")
	unit := string(f.svc.installed[filepath.Join(l.SystemdUserDir, "syre-hub.service")])
	contains(t, unit, unitArg(filepath.Join(e.SystemBinDir, "syre")))
	if out := g.run(t); !strings.Contains(out, "Everything is already set up.") || strings.Contains(out, "remove:") {
		t.Errorf("second run:\n%s", out)
	}
}

func TestPackageWithoutDesktopFileGetsUserLauncher(t *testing.T) {
	f, e := managedFixture(t, "linux", "pacman-nodesktop")
	f.run(t)
	desk, err := os.ReadFile(f.s.DesktopEntryPath())
	if err != nil || !strings.Contains(string(desk), "Exec="+desktopQuote(filepath.Join(e.SystemBinDir, "syre"))+" app") {
		t.Errorf("launcher: %v\n%s", err, desk)
	}
}

func TestMiseSetupUsesShims(t *testing.T) {
	f, _ := managedFixture(t, "linux", "mise")
	shim := f.s.Bin.Syre
	if !strings.HasSuffix(shim, filepath.Join("shims", "syre")) {
		t.Fatalf("syre = %s", shim)
	}
	out := f.run(t)
	contains(t, out, "use      binaries  package  mise: "+shim)
	desk, _ := os.ReadFile(f.s.DesktopEntryPath())
	contains(t, string(desk), "Exec="+desktopQuote(shim)+" app")
	contains(t, string(f.svc.installed[filepath.Join(f.s.Layout.SystemdUserDir, "syre-hub.service")]), unitArg(shim))
	if _, err := os.Stat(filepath.Join(f.s.Layout.BinDir, "syre")); err == nil {
		t.Error("copied syre")
	}
	// The path step only warns: setup leaves PATH to mise.
	contains(t, out, "mise normally puts it there")
}

func TestHomebrewSetupOnMac(t *testing.T) {
	f, _ := managedFixture(t, "darwin", "homebrew")
	brew := f.s.Bin.Syre
	f.run(t)
	l := f.s.Layout
	exe, err := os.ReadFile(filepath.Join(l.AppDir, "Contents", "MacOS", MacLauncherName))
	if err != nil || !bytes.Equal(exe, MacLauncher()) {
		t.Errorf("launcher %v (%d bytes)", err, len(exe))
	}
	// The launcher runs the managed syre, named in Info.plist.
	info, _ := os.ReadFile(filepath.Join(l.AppDir, "Contents", "Info.plist"))
	contains(t, string(info), "<key>SyreExecutable</key>\n  <string>"+brew+"</string>")
	if _, err := os.Stat(filepath.Join(l.BinDir, "syre")); err == nil {
		t.Error("copied syre into Syre.app")
	}
	plist := string(f.svc.installed[filepath.Join(l.LaunchAgentsDir, "dev.syre.hub.plist")])
	contains(t, plist, "<string>"+brew+"</string>")
}

func TestWingetSetup(t *testing.T) {
	f, _ := managedFixture(t, "windows", "winget")
	alias := f.s.Bin.Syre
	if !strings.HasSuffix(alias, filepath.Join("WinGet", "Links", "syre.exe")) {
		t.Fatalf("syre = %s", alias)
	}
	// An earlier install.ps1 setup left its Apps & features entry and Path entry.
	f.reg.keys[UninstallKey] = map[string]any{"DisplayName": "Syre"}
	f.reg.path = `C:\Windows;` + filepath.Dir(alias)
	pathBefore := f.reg.path

	out := f.run(t)
	contains(t, out, "use      binaries  package  winget: "+alias, "(remove: winget lists Syre in Apps & features)")
	if _, ok := f.reg.keys[UninstallKey]; ok {
		t.Error("kept a second Apps & features entry")
	}
	if f.reg.path != pathBefore {
		t.Errorf("Path changed: %q", f.reg.path)
	}
	contains(t, strings.Join(f.runner.calls, "\n"), "--headless "+shellquote.WindowsArg(alias)+" app")

	// Uninstall must not take WinGet\Links off the Path.
	f.out.Reset()
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.reg.path != pathBefore {
		t.Errorf("uninstall changed Path: %q", f.reg.path)
	}
	contains(t, f.out.String(), "remove them with: winget uninstall --id Syre.Syre")
}

func TestPackageDesktopEntryMatchesSetup(t *testing.T) {
	// deploy/packaging/syre.desktop is what the .deb/.rpm/Arch packages install.
	have, err := os.ReadFile(filepath.Join("..", "..", "deploy", "packaging", "syre.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	if string(have) != string(PackageDesktopEntry()) {
		t.Errorf("deploy/packaging/syre.desktop is out of date; want:\n%s", PackageDesktopEntry())
	}
}
