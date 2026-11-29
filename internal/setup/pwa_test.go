package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeShim(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func chromeShimPlist(url string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleExecutable</key>
	<string>app_mode_loader</string>
	<key>CrAppModeShortcutName</key>
	<string>Syre — Distributed Agent Control Plane</string>
	<key>CrAppModeShortcutURL</key>
	<string>` + url + `</string>
</dict>
</plist>
`
}

func TestSetupReportsAMacPWAShim(t *testing.T) {
	f := newFixture(t, "darwin")
	home := f.s.Layout.Home
	chrome := filepath.Join(home, "Applications", "Chrome Apps.localized", "Syre — Distributed Agent Control Plane.app")
	edge := filepath.Join(home, "Applications", "Edge Apps.localized", "Syre.app")
	other := filepath.Join(home, "Applications", "Chrome Apps.localized", "Left City.app")
	elsewhere := filepath.Join(home, "Applications", "Chrome Apps.localized", "Work Syre.app")
	writeShim(t, filepath.Join(chrome, "Contents", "Info.plist"), chromeShimPlist("http://127.0.0.1:8420/"))
	writeShim(t, filepath.Join(edge, "Contents", "Info.plist"), chromeShimPlist("http://localhost:8420/"))
	writeShim(t, filepath.Join(other, "Contents", "Info.plist"), chromeShimPlist("https://leftcity.example/"))
	writeShim(t, filepath.Join(elsewhere, "Contents", "Info.plist"), chromeShimPlist("http://127.0.0.1:9999/"))

	out := f.run(t)
	contains(t, out,
		"  found    launcher  pwa      "+chrome+" (a browser's app for this hub; Syre.app replaces it: `syre setup --remove-pwa` removes it, and Syre in chrome://apps)",
		"  found    launcher  pwa      "+edge+" (")
	for _, no := range []string{other, elsewhere} {
		if strings.Contains(out, no) {
			t.Errorf("reported %s:\n%s", no, out)
		}
	}
	if _, err := os.Stat(chrome); err != nil {
		t.Error("setup removed the user's PWA")
	}

	f.out.Reset()
	if err := f.s.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	contains(t, f.out.String(), "launcher  found    pwa      "+chrome+" (")

	// --remove-pwa (SYR-MAZXQ): the dry run says what would go; the real run removes
	// this hub's shims only, and names the browser page that removes the app.
	f.s.Opts.RemovePWA, f.s.Opts.DryRun = true, true
	out = f.run(t)
	contains(t, out, "  remove   launcher  pwa      "+chrome+" (and remove Syre in chrome://apps)",
		"  remove   launcher  pwa      "+edge+" (and remove Syre in edge://apps)")
	if _, err := os.Stat(chrome); err != nil {
		t.Fatal("the dry run removed a PWA")
	}
	f.s.Opts.DryRun = false
	out = f.run(t)
	contains(t, out, "  removed  launcher  pwa      "+chrome+" (also remove Syre in chrome://apps, or the browser makes it again)")
	for _, gone := range []string{chrome, edge} {
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s left", gone)
		}
	}
	for _, kept := range []string{other, elsewhere} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s removed", kept)
		}
	}
	f.s.Opts.RemovePWA = false

	// --no-launcher: setup leaves launchers to the user, so says nothing about them.
	f.s.Opts.NoLauncher = true
	if out := f.run(t); strings.Contains(out, "pwa") {
		t.Errorf("--no-launcher reported a PWA:\n%s", out)
	}
}

func TestSetupReportsALinuxPWAShim(t *testing.T) {
	f := newFixture(t, "linux")
	apps := filepath.Join(f.s.Layout.DataHome, "applications")
	installed := filepath.Join(apps, "chrome-dffpclcogngfebdeolfeloidibhafebe-Default.desktop")
	shortcut := filepath.Join(apps, "msedge-abc-Default.desktop")
	unrelated := filepath.Join(apps, "chrome-zzz-Default.desktop")
	writeShim(t, installed, "#!/usr/bin/env xdg-open\n[Desktop Entry]\nVersion=1.0\nTerminal=false\nType=Application\n"+
		"Name=Syre — Distributed Agent Control Plane\nExec=/opt/google/chrome/google-chrome --profile-directory=Default --app-id=dffpclcogngfebdeolfeloidibhafebe\n"+
		"Icon=chrome-dffpclcogngfebdeolfeloidibhafebe-Default\nStartupWMClass=crx_dffpclcogngfebdeolfeloidibhafebe\n")
	writeShim(t, shortcut, "[Desktop Entry]\nName=Hub\nExec=/usr/bin/microsoft-edge --app=http://127.0.0.1:8420/ --profile-directory=Default\n")
	writeShim(t, unrelated, "[Desktop Entry]\nName=Left City\nExec=/opt/google/chrome/google-chrome --app-id=zzz\n")

	out := f.run(t)
	contains(t, out,
		"  found    launcher  pwa      "+installed+" (a browser's app for this hub; Syre in your applications (syre.desktop) replaces it",
		"  found    launcher  pwa      "+shortcut+" (")
	if strings.Contains(out, unrelated) {
		t.Errorf("reported an unrelated app:\n%s", out)
	}
	if _, err := os.Stat(installed); err != nil {
		t.Error("setup removed the user's PWA")
	}
}

func TestIsHubURL(t *testing.T) {
	host, _ := os.Hostname()
	for u, want := range map[string]bool{
		"http://127.0.0.1:8420/":              true,
		"http://localhost:8420/":              true,
		"http://[::1]:8420/":                  true,
		"http://" + host + ":8420/":           true,
		"http://127.0.0.1:8421/":              false,
		"http://127.0.0.1/":                   false,
		"http://192.0.2.7:8420/":              false,
		"https://other.example:8420/":         false,
		"file:///Users/a/127.0.0.1:8420.html": false,
		"":                                    false,
	} {
		if got := isHubURL(u, 8420); got != want {
			t.Errorf("isHubURL(%q) = %v, want %v", u, got, want)
		}
	}
}

// A Syre.app someone copied to /Applications is ours too: setup removes it, and leaves
// any other app named Syre.app alone (SYR-MAZXQ).
func TestSetupRemovesAnOlderSyreAppCopy(t *testing.T) {
	f := newFixture(t, "darwin")
	f.s.Layout.SystemAppsDir = filepath.Join(f.s.Layout.Home, "SystemApplications")
	stale := filepath.Join(f.s.Layout.SystemAppsDir, "Syre.app")
	writeShim(t, filepath.Join(stale, "Contents", "Info.plist"),
		"<plist><dict><key>CFBundleIdentifier</key><string>"+BundleID+"</string></dict></plist>")
	out := f.run(t)
	contains(t, out, "  update   launcher  app      "+stale+" (remove: an older copy of "+f.s.Layout.AppDir+")")
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("the older copy is still there")
	}
	writeShim(t, filepath.Join(stale, "Contents", "Info.plist"),
		"<plist><dict><key>CFBundleIdentifier</key><string>com.example.syre</string></dict></plist>")
	if out := f.run(t); strings.Contains(out, stale) {
		t.Errorf("touched another app:\n%s", out)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatal("removed another app")
	}
}
