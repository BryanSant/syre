package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The syre:// scheme (SYR-RAA5X): setup registers it on each OS, uninstall removes it,
// and no handler passes the URL on in a way that changes what syre open does.

func uninstall(t *testing.T, f *fixture) string {
	t.Helper()
	f.out.Reset()
	if err := f.s.Uninstall(context.Background()); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, f.out)
	}
	return f.out.String()
}

func TestSchemeMac(t *testing.T) {
	f := newFixture(t, "darwin")
	f.run(t)
	l := f.s.Layout
	plist, err := os.ReadFile(filepath.Join(l.AppDir, "Contents", "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(plist, new(struct{})); err != nil {
		t.Fatalf("Info.plist is not XML: %v", err)
	}
	contains(t, string(plist),
		"<key>CFBundleURLTypes</key>",
		"<key>CFBundleURLSchemes</key>\n      <array>\n        <string>syre</string>",
		"<key>CFBundleExecutable</key>\n  <string>"+MacLauncherName+"</string>")
	if strings.Contains(string(plist), "SyreExecutable") {
		t.Error("a launcher beside its syre names one")
	}
	// The executable is the compiled launcher (a shell script never sees the URL's Apple
	// Event): a universal Mach-O with arm64 and x86_64.
	exe, err := os.ReadFile(filepath.Join(l.AppDir, "Contents", "MacOS", MacLauncherName))
	if err != nil || !bytes.Equal(exe, MacLauncher()) {
		t.Fatalf("launcher: %v", err)
	}
	if len(exe) < 8 || binary.BigEndian.Uint32(exe) != 0xcafebabe || binary.BigEndian.Uint32(exe[4:]) != 2 {
		t.Fatalf("launcher is not a two-architecture universal binary")
	}
	contains(t, strings.Join(f.runner.calls, "\n"), "lsregister -f "+l.AppDir)

	uninstall(t, f)
	if _, err := os.Stat(l.AppDir); err == nil {
		t.Error("Syre.app (and its URL type) left")
	}
	contains(t, strings.Join(f.runner.calls, "\n"), "lsregister -u "+l.AppDir)
}

func TestMacLauncherReadsOnlyDeepLinks(t *testing.T) {
	// The launcher signs in with plain `syre open --json` whatever a URL says. The only
	// part of a syre:// URL it reads is a deep link from a fixed list (syre://open/updates,
	// /settings, /fleet/<sid>; SYR-4X3J3), through DeepLinkPath and nowhere else.
	src, err := os.ReadFile(filepath.Join("maclauncher", "launcher.m"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	contains(t, s, `t.arguments = @[ @"open", @"--json" ];`, "kAEGetURL")
	contains(t, s, `for (NSString *allowed in @[ @"/updates", @"/settings" ])`, `[p hasPrefix:@"/fleet/"] && p.length < 64 && IsAppPath(p)`)
	if n := strings.Count(s, "keyDirectObject"); n != 1 {
		t.Errorf("launcher.m reads the URL %d times; only getURL may, through DeepLinkPath", n)
	}
	if !strings.Contains(s, "DeepLinkPath([[event paramDescriptorForKeyword:keyDirectObject] stringValue])") {
		t.Error("getURL reads the URL other than through DeepLinkPath")
	}
}

func TestSchemeLinux(t *testing.T) {
	f := newFixture(t, "linux")
	l := f.s.Layout
	// The user's own defaults stay.
	mimeapps := f.s.MimeAppsPath()
	_ = os.MkdirAll(filepath.Dir(mimeapps), 0o755)
	mine := "[Default Applications]\ntext/html=firefox.desktop\n\n[Added Associations]\nimage/png=gimp.desktop;\n"
	if err := os.WriteFile(mimeapps, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	desk, err := os.ReadFile(filepath.Join(l.DataHome, "applications", "syre.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(desk), "Exec="+desktopQuote(f.s.Bin.Syre)+" app %u\n", "MimeType=x-scheme-handler/syre;\n", "StartupWMClass=syre\n")
	have, _ := os.ReadFile(mimeapps)
	want := "[Default Applications]\ntext/html=firefox.desktop\nx-scheme-handler/syre=syre.desktop;\n\n[Added Associations]\nimage/png=gimp.desktop;\n"
	if string(have) != want {
		t.Errorf("mimeapps.list:\n%s\nwant:\n%s", have, want)
	}
	if out := f.run(t); !strings.Contains(out, "Everything is already set up.") {
		t.Errorf("second run changed something:\n%s", out)
	}

	out := uninstall(t, f)
	contains(t, out, "remove   launcher  mime     "+mimeapps)
	if have, _ := os.ReadFile(mimeapps); string(have) != mine {
		t.Errorf("uninstall left mimeapps.list:\n%s\nwant:\n%s", have, mine)
	}
}

func TestSchemeLinuxPackage(t *testing.T) {
	// A package's system-wide syre.desktop handles the scheme too, with the same default.
	if !strings.Contains(string(PackageDesktopEntry()), "MimeType=x-scheme-handler/syre;") {
		t.Error("package desktop entry lacks the scheme")
	}
	f, _ := managedFixture(t, "linux", "dpkg")
	f.run(t)
	if mimeDefault(readFile(t, f.s.MimeAppsPath()), "x-scheme-handler/syre") != "syre.desktop" {
		t.Error("no syre:// default for the package's entry")
	}
}

func TestSetMimeDefault(t *testing.T) {
	const m = "x-scheme-handler/syre"
	cases := []struct{ in, desktop, want string }{
		{"", "syre.desktop", "[Default Applications]\nx-scheme-handler/syre=syre.desktop;\n"},
		{"[Added Associations]\na=b;\n", "syre.desktop", "[Added Associations]\na=b;\n[Default Applications]\nx-scheme-handler/syre=syre.desktop;\n"},
		{"[Default Applications]\nx-scheme-handler/syre=other.desktop\n", "syre.desktop", "[Default Applications]\nx-scheme-handler/syre=syre.desktop;\n"},
		{"[Default Applications]\nx-scheme-handler/syre=syre.desktop;\nt=f\n", "", "[Default Applications]\nt=f\n"},
		// Another section's line for the same type is not the default.
		{"[Added Associations]\nx-scheme-handler/syre=syre.desktop;\n", "", "[Added Associations]\nx-scheme-handler/syre=syre.desktop;\n"},
	}
	for _, c := range cases {
		if got := setMimeDefault(c.in, m, c.desktop); got != c.want {
			t.Errorf("setMimeDefault(%q, %q) = %q, want %q", c.in, c.desktop, got, c.want)
		}
	}
	if got := mimeDefault("[Default Applications]\nx-scheme-handler/syre = a.desktop;b.desktop;\n", m); got != "a.desktop" {
		t.Errorf("mimeDefault = %q", got)
	}
	if got := mimeDefault("[Added Associations]\nx-scheme-handler/syre=a.desktop;\n", m); got != "" {
		t.Errorf("mimeDefault outside defaults = %q", got)
	}
}

func TestSchemeWindows(t *testing.T) {
	f := newFixture(t, "windows")
	out := f.run(t)
	contains(t, out, `create   launcher  registry HKCU\`+ProtocolKey)
	root := f.reg.keys[ProtocolKey]
	if root[""] != "URL:Syre" {
		t.Errorf("default value = %v", root[""])
	}
	if v, ok := root["URL Protocol"]; !ok || v != "" {
		t.Errorf("URL Protocol = %v %v", v, ok)
	}
	if icon := f.reg.keys[ProtocolKey+`\DefaultIcon`][""]; icon != f.s.icoPath()+",0" {
		t.Errorf("icon = %v", icon)
	}
	cmd, _ := f.reg.keys[ProtocolKey+`\shell\open\command`][""].(string)
	want := `"` + f.s.conhost() + `" --headless "` + f.s.Bin.Syre + `" open`
	if cmd != want {
		t.Errorf("command = %q, want %q", cmd, want)
	}
	if strings.Contains(cmd, "%") {
		t.Errorf("the command passes the URL on: %q", cmd)
	}
	contains(t, f.run(t), `ok       launcher  registry HKCU\`+ProtocolKey)
	// A changed command is put back.
	f.reg.keys[ProtocolKey+`\shell\open\command`] = map[string]any{"": "calc.exe"}
	contains(t, f.run(t), `update   launcher  registry HKCU\`+ProtocolKey)

	// Uninstall deletes subkeys before their parent (the fake refuses otherwise).
	uninstall(t, f)
	for k := range f.reg.keys {
		if strings.HasPrefix(k, ProtocolKey) {
			t.Errorf("left %s", k)
		}
	}
}
