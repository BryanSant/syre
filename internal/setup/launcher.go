package setup

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// lsregister registers an app bundle with Launch Services (Spotlight, Open With).
const lsregister = "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

// BundleID is the macOS bundle identifier of Syre.app.
const BundleID = "dev.syre.app"

// launcherSteps installs the launcher that runs `syre open`.
func (s *Setup) launcherSteps() []*step {
	switch s.Layout.GOOS {
	case "linux":
		return s.linuxLauncher()
	case "darwin":
		return s.macLauncher()
	case "windows":
		return s.windowsLauncher()
	}
	return nil
}

// afterLauncherRemoved refreshes the desktop's caches once the launcher is gone.
func (s *Setup) afterLauncherRemoved(ctx context.Context) {
	if s.Opts.DryRun {
		return
	}
	switch s.Layout.GOOS {
	case "linux":
		s.runOptional(ctx, "update-desktop-database", s.applicationsDir())
		s.runOptional(ctx, "gtk-update-icon-cache", "-f", "-t", s.iconTheme())
	case "darwin":
		s.runOptional(ctx, lsregister, "-u", s.Layout.AppDir)
	}
}

// pathSteps put syre on the user's PATH: Windows adds BinDir to the user's Path; Linux
// and macOS link it into a bin directory on PATH or add one (shellpath.go, SYR-3N286).
// A package manager's install is left as it is.
func (s *Setup) pathSteps() []*step {
	if s.Bin.Managed || s.Layout.GOOS == "windows" {
		return []*step{s.pathStep()}
	}
	return s.shellPathSteps()
}

// pathStep is the PATH step of a package manager's install (it only warns) and of
// Windows (the user's Path).
func (s *Setup) pathStep() *step {
	dir := s.Layout.BinDir
	if s.Bin.Managed {
		// The package manager puts its stable path on PATH (or the user did): setup
		// only says when it is not, and leaves PATH alone (uninstall must not take
		// WinGet\Links off it).
		dir = filepath.Dir(s.Bin.Syre)
		return &step{
			part: PartPath, kind: "path", target: dir,
			check: func(context.Context) (State, string) {
				path := s.PATH
				if s.Layout.GOOS == "windows" && s.Registry != nil {
					if p, err := s.Registry.UserPath(); err == nil {
						path += ";" + p
					}
				}
				if onPath(s.Layout.GOOS, path, dir) {
					return OK, ""
				}
				return Warn, "not on your PATH; " + s.Bin.Package.Manager + " normally puts it there (open a new terminal)"
			},
		}
	}
	if s.Layout.GOOS == "windows" {
		return &step{
			part: PartPath, kind: "registry", target: `HKCU\Environment\Path += ` + dir,
			check: func(context.Context) (State, string) {
				if s.Registry == nil {
					return Warn, "no registry"
				}
				p, err := s.Registry.UserPath()
				if err != nil {
					return Warn, err.Error()
				}
				if onPath("windows", p, dir) {
					return OK, ""
				}
				return Missing, "new terminals find syre"
			},
			apply: func(context.Context) error {
				p, err := s.Registry.UserPath()
				if err != nil {
					return err
				}
				if p != "" && !strings.HasSuffix(p, ";") {
					p += ";"
				}
				return s.Registry.SetUserPath(p + dir)
			},
			remove: func(context.Context) error {
				p, err := s.Registry.UserPath()
				if err != nil {
					return err
				}
				var keep []string
				for _, e := range strings.Split(p, ";") {
					if e != "" && !onPath("windows", e, dir) {
						keep = append(keep, e)
					}
				}
				return s.Registry.SetUserPath(strings.Join(keep, ";"))
			},
		}
	}
	return &step{part: PartPath, kind: "path", target: dir} // not reached: shellPathSteps
}

// --- Linux: XDG desktop entry and hicolor icons ---

func (s *Setup) applicationsDir() string { return filepath.Join(s.Layout.DataHome, "applications") }
func (s *Setup) iconTheme() string       { return filepath.Join(s.Layout.DataHome, "icons", "hicolor") }

// DesktopEntryPath is the Linux launcher.
func (s *Setup) DesktopEntryPath() string { return filepath.Join(s.applicationsDir(), "syre.desktop") }

// desktopQuote quotes an Exec argument per the Desktop Entry spec: in double quotes,
// with `"`, "`", "$" and "\" escaped by a backslash, and "%" doubled.
func desktopQuote(arg string) string {
	if !strings.ContainsAny(arg, " \t\n\"'\\><~|&;$*?#()`%") {
		return arg
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", "$", `\$`)
	q := `"` + r.Replace(arg) + `"`
	// The value is a string first: its own escapes double every backslash again.
	q = strings.ReplaceAll(q, `\`, `\\`)
	return strings.ReplaceAll(q, "%", "%%")
}

// DesktopEntry renders syre.desktop. It runs the desktop app, `syre app` (SYR-MAZXQ),
// whose window's WM_CLASS and Wayland app_id are "syre" (StartupWMClass). It also
// handles syre:// URLs (SYR-RAA5X): the desktop passes the URL as %u, one argument that
// `syre app` accepts and ignores.
func DesktopEntry(syre string) []byte {
	return []byte(`[Desktop Entry]
Type=Application
Version=1.5
Name=Syre
GenericName=Agent control plane
Comment=Run and watch coding agents on your machines
Exec=` + desktopQuote(syre) + ` app %u
TryExec=` + syre + `
Icon=syre
Terminal=false
Categories=Development;
Keywords=agents;claude;codex;
MimeType=` + schemeMime + `;
StartupNotify=false
StartupWMClass=syre
X-Syre-Generated=syre setup
`)
}

// schemeMime is the syre:// scheme's MIME type on Linux.
const schemeMime = "x-scheme-handler/" + URLScheme

// MimeAppsPath is the user's mimeapps.list, where setup makes syre.desktop the default
// handler of syre:// URLs.
func (s *Setup) MimeAppsPath() string { return filepath.Join(s.Layout.ConfigHome, "mimeapps.list") }

const mimeDefaults = "[Default Applications]"

// mimeDefault is the desktop file mimeapps.list makes the default for mime, or "".
func mimeDefault(list, mime string) string {
	in := false
	for _, line := range strings.Split(list, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			in = t == mimeDefaults
			continue
		}
		if k, v, ok := strings.Cut(t, "="); in && ok && strings.TrimSpace(k) == mime {
			first, _, _ := strings.Cut(strings.TrimSpace(v), ";")
			return first
		}
	}
	return ""
}

// setMimeDefault returns list with desktop the default for mime ("" desktop: no
// default), keeping every other line.
func setMimeDefault(list, mime, desktop string) string {
	lines := strings.Split(strings.TrimRight(list, "\n"), "\n")
	if list == "" {
		lines = nil
	}
	var out []string
	in, found, done := false, false, false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			if in && !done && desktop != "" {
				// At the end of the section, before the blank lines that end it.
				i := len(out)
				for i > 0 && strings.TrimSpace(out[i-1]) == "" {
					i--
				}
				out = append(out[:i], append([]string{mime + "=" + desktop + ";"}, out[i:]...)...)
				done = true
			}
			in = t == mimeDefaults
			found = found || in
			out = append(out, line)
			continue
		}
		if k, _, ok := strings.Cut(t, "="); in && ok && strings.TrimSpace(k) == mime {
			continue
		}
		out = append(out, line)
	}
	if desktop != "" && !done {
		if !found {
			out = append(out, mimeDefaults)
		}
		out = append(out, mime+"="+desktop+";")
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// schemeDefaultStep makes syre.desktop (the user's or the package's) the default
// handler of syre:// URLs in mimeapps.list; uninstall takes that line out again.
func (s *Setup) schemeDefaultStep() *step {
	path := s.MimeAppsPath()
	const desktop = "syre.desktop"
	read := func() string {
		b, _ := os.ReadFile(path)
		return string(b)
	}
	return &step{
		part: PartLauncher, kind: "mime", target: path + " " + schemeMime,
		check: func(context.Context) (State, string) {
			switch mimeDefault(read(), schemeMime) {
			case desktop:
				return OK, ""
			case "":
				return Missing, ""
			default:
				return Outdated, ""
			}
		},
		apply: func(context.Context) error {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			return writeAtomic(path, []byte(setMimeDefault(read(), schemeMime, desktop)), 0o644)
		},
		remove: func(context.Context) error {
			have := read()
			if mimeDefault(have, schemeMime) != desktop {
				return nil
			}
			rest := setMimeDefault(have, schemeMime, "")
			if t := strings.TrimSpace(rest); t == "" || t == mimeDefaults {
				return removeIfExists(path) // only setup's line was in it
			}
			return writeAtomic(path, []byte(rest), 0o644)
		},
		preview: func() string { return mimeDefaults + "\n" + schemeMime + "=" + desktop + ";\n" },
	}
}

// PackageDesktopEntry is the system-wide syre.desktop the .deb, .rpm and Arch packages
// install (deploy/packaging/syre.desktop, kept equal by a test): setup's entry for
// /usr/bin/syre, without the marker that says setup wrote it.
func PackageDesktopEntry() []byte {
	return bytes.Replace(DesktopEntry("/usr/bin/syre"), []byte("X-Syre-Generated=syre setup\n"), nil, 1)
}

// iconPaths are the user's hicolor icons the Linux launcher installs.
func (s *Setup) iconPaths() []string {
	var paths []string
	for _, px := range iconSizes {
		paths = append(paths, filepath.Join(s.iconTheme(), fmt.Sprintf("%dx%d", px, px), "apps", "syre.png"))
	}
	return append(paths, filepath.Join(s.iconTheme(), "scalable", "apps", "syre.svg"))
}

func (s *Setup) linuxLauncher() []*step {
	if desktop := s.Bin.Package.DesktopFile; s.Bin.Managed && desktop != "" {
		// The package ships the launcher and icons system-wide. A second, per-user
		// syre.desktop would shadow it, so one an earlier setup made goes.
		why := "the package's " + desktop + " replaces it"
		var steps []*step
		for _, p := range s.iconPaths() {
			steps = append(steps, s.supersededStep(PartLauncher, p, "", why, false))
		}
		steps = append(steps,
			s.supersededStep(PartLauncher, s.DesktopEntryPath(), "", why, false),
			s.schemeDefaultStep(),
			s.commandStep(PartLauncher, "update-desktop-database", s.applicationsDir()),
			s.commandStep(PartLauncher, "gtk-update-icon-cache", "-f", "-t", s.iconTheme()),
		)
		return steps
	}
	var steps []*step
	for _, px := range iconSizes {
		px := px
		dir := fmt.Sprintf("%dx%d", px, px)
		steps = append(steps, s.fileStep(PartLauncher, filepath.Join(s.iconTheme(), dir, "apps", "syre.png"), 0o644,
			func() []byte { return iconPNG(px) }, false))
	}
	steps = append(steps,
		s.fileStep(PartLauncher, filepath.Join(s.iconTheme(), "scalable", "apps", "syre.svg"), 0o644, iconSVG, false),
		s.fileStep(PartLauncher, s.DesktopEntryPath(), 0o644, func() []byte { return DesktopEntry(s.Bin.Syre) }, true),
		s.schemeDefaultStep(),
		s.commandStep(PartLauncher, "update-desktop-database", s.applicationsDir()),
		s.commandStep(PartLauncher, "gtk-update-icon-cache", "-f", "-t", s.iconTheme()),
		s.commandStep(PartLauncher, "xdg-desktop-menu", "forceupdate"),
	)
	return steps
}

// --- macOS: ~/Applications/Syre.app ---

// URLScheme is the scheme the launcher handles (SYR-RAA5X): the signed-out page on a
// loopback hub links to syre://open, which runs `syre open`. Every handler ignores the
// rest of the URL, so a link can only ever run plain `syre open`.
const URLScheme = "syre"

// MacAppWindowKey marks a Syre.app that shows Syre in its own window (SYR-MAZXQ): `syre
// open` starts such an app instead of the browser. An older Syre.app ran plain `syre
// open`, so starting it from syre open would loop.
const MacAppWindowKey = "SyreAppWindow"

// InfoPlist renders Syre.app's Info.plist. syre is the syre its launcher runs when that
// is not the one beside it (a package manager's stable path), else "".
//
// Syre.app is a regular app with a Dock icon and a window (SYR-MAZXQ). App Transport
// Security allows plain http in its web view: the page is the user's own hub, on
// loopback unless they put it on the LAN.
func InfoPlist(version, syre string) []byte {
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	if version == "" {
		version = "0"
	}
	exe := ""
	if syre != "" {
		exe = "  <key>SyreExecutable</key>\n  <string>" + esc(syre) + "</string>\n"
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>Syre</string>
  <key>CFBundleExecutable</key>
  <string>` + MacLauncherName + `</string>
  <key>CFBundleIconFile</key>
  <string>Syre</string>
  <key>CFBundleIdentifier</key>
  <string>` + BundleID + `</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>Syre</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>` + esc(version) + `</string>
  <key>CFBundleURLTypes</key>
  <array>
    <dict>
      <key>CFBundleURLName</key>
      <string>` + BundleID + `</string>
      <key>CFBundleURLSchemes</key>
      <array>
        <string>` + URLScheme + `</string>
      </array>
    </dict>
  </array>
  <key>CFBundleVersion</key>
  <string>` + esc(version) + `</string>
  <key>LSApplicationCategoryType</key>
  <string>public.app-category.developer-tools</string>
  <key>LSMinimumSystemVersion</key>
  <string>11.0</string>
  <key>NSAppTransportSecurity</key>
  <dict>
    <key>NSAllowsArbitraryLoadsInWebContent</key>
    <true/>
    <key>NSAllowsLocalNetworking</key>
    <true/>
  </dict>
  <key>NSMicrophoneUsageDescription</key>
  <string>Syre uses your microphone for voice dictation in chat.</string>
  <key>NSSpeechRecognitionUsageDescription</key>
  <string>Syre uses speech recognition to transcribe voice dictation in chat.</string>
  <key>NSHighResolutionCapable</key>
  <true/>
  <key>NSSupportsAutomaticTermination</key>
  <false/>
  <key>` + MacAppWindowKey + `</key>
  <true/>
` + exe + `</dict>
</plist>
`)
}

// MacLauncherName is Syre.app's executable. Not "Syre": the default macOS file system
// ignores case, so it would be the syre binary beside it.
const MacLauncherName = "syre-launcher"

// macLauncherBinary is Syre.app's executable, maclauncher/launcher.m prebuilt by `make
// mac-launcher` (syre itself builds without cgo, on any host). It runs `syre open` on a
// launch, on another launch while it is still running, and on a syre:// URL: macOS
// delivers the last two as Apple Events, which a shell script never sees.
//
//go:embed maclauncher/syre-launcher
var macLauncherBinary []byte

// MacLauncher is Syre.app's executable.
func MacLauncher() []byte { return macLauncherBinary }

func (s *Setup) macLauncher() []*step {
	app := s.Layout.AppDir
	syre := ""
	if s.Bin.Managed {
		// The binaries live elsewhere: the launcher runs the managed syre.
		syre = s.Bin.Syre
	}
	return []*step{
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "Info.plist"), 0o644, func() []byte { return InfoPlist(s.Version, syre) }, true),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "PkgInfo"), 0o644, func() []byte { return []byte("APPL????") }, true),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "Resources", "Syre.icns"), 0o644, ICNS, false),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "MacOS", MacLauncherName), 0o755, MacLauncher, false),
		// -f re-reads Info.plist, so an earlier Syre.app gains the syre:// scheme.
		s.commandStep(PartLauncher, lsregister, "-f", app),
		s.staleAppStep(),
	}
}

// staleAppStep removes a copy of our own launcher outside AppDir (SYR-MAZXQ): a
// Syre.app someone dragged to /Applications. Spotlight and the Dock would offer it
// beside the real one, and it may run another syre. Only a bundle with our identifier
// goes; removing one that needs an administrator is reported, not fatal.
func (s *Setup) staleAppStep() *step {
	target := ""
	if s.Layout.SystemAppsDir != "" {
		target = filepath.Join(s.Layout.SystemAppsDir, "Syre.app")
	}
	return &step{
		part: PartLauncher, kind: "app", target: target, quiet: true,
		check: func(context.Context) (State, string) {
			if target == "" || target == s.Layout.AppDir || !isOurApp(target) {
				return OK, ""
			}
			return Outdated, "remove: an older copy of " + s.Layout.AppDir
		},
		apply: func(ctx context.Context) error {
			if err := os.RemoveAll(target); err != nil {
				s.printf("  (could not remove %s: %v; remove it in the Finder)\n", target, err)
				return nil
			}
			s.runOptional(ctx, lsregister, "-u", target)
			return nil
		},
	}
}

// isOurApp reports whether app is a bundle with Syre.app's identifier.
func isOurApp(app string) bool {
	f, err := os.Open(filepath.Join(app, "Contents", "Info.plist"))
	if err != nil {
		return false
	}
	defer f.Close()
	return plistString(f, "CFBundleIdentifier") == BundleID
}

// --- Windows: Start menu shortcut, icon and Apps & features entry ---

// UninstallKey is the Apps & features entry (under HKCU).
const UninstallKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\Syre`

func (s *Setup) icoPath() string { return filepath.Join(s.Layout.BinDir, "syre.ico") }

func (s *Setup) conhost() string {
	return filepath.Join(s.Layout.SystemRoot, "System32", "conhost.exe")
}

// Shortcut is a Windows .lnk the launcher writes.
type Shortcut struct {
	Path, Target, Arguments, WorkDir, Icon, Description string
}

// AppUserModelID is the Syre app's Windows AppUserModelID (SYR-MAZXQ): its toasts,
// its taskbar button and the Start menu shortcut carry it, so they group as one app.
const AppUserModelID = "Syre.Syre"

// syreShortcut is the windowless launcher: conhost --headless hosts syre's console
// without showing a window (the way syred's logon task runs), and runs the desktop app
// (`syre app`, a WebView2 window: SYR-MAZXQ).
func (s *Setup) syreShortcut(path string) Shortcut {
	return Shortcut{
		Path:        path,
		Target:      s.conhost(),
		Arguments:   "--headless " + windowsQuote(s.Bin.Syre) + " app",
		WorkDir:     filepath.Dir(s.Bin.Syre),
		Icon:        s.icoPath() + ",0",
		Description: "Open Syre",
	}
}

func windowsQuote(v string) string {
	if strings.ContainsAny(v, " \t") {
		return `"` + v + `"`
	}
	return v
}

// psQuote is a PowerShell single-quoted string literal.
func psQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

// lnkAppIDType sets a .lnk's System.AppUserModel.ID through IPropertyStore, which
// WScript.Shell does not reach (C# for Add-Type, on one line).
const lnkAppIDType = `using System; using System.Runtime.InteropServices; ` +
	`public static class SyreLnk { ` +
	`[ComImport, Guid("00021401-0000-0000-C000-000000000046")] class ShellLink {} ` +
	`[ComImport, InterfaceType(ComInterfaceType.InterfaceIsIUnknown), Guid("0000010b-0000-0000-C000-000000000046")] ` +
	`interface IPersistFile { void GetClassID(out Guid c); [PreserveSig] int IsDirty(); ` +
	`void Load([MarshalAs(UnmanagedType.LPWStr)] string f, uint m); void Save([MarshalAs(UnmanagedType.LPWStr)] string f, bool r); ` +
	`void SaveCompleted([MarshalAs(UnmanagedType.LPWStr)] string f); void GetCurFile([MarshalAs(UnmanagedType.LPWStr)] out string f); } ` +
	`[StructLayout(LayoutKind.Sequential, Pack = 4)] struct PKey { public Guid Fmt; public uint Pid; } ` +
	`[StructLayout(LayoutKind.Explicit)] struct PropVariant { [FieldOffset(0)] public ushort Vt; [FieldOffset(8)] public IntPtr P; [FieldOffset(16)] public IntPtr Pad; } ` +
	`[ComImport, InterfaceType(ComInterfaceType.InterfaceIsIUnknown), Guid("886D8EEB-8CF2-4446-8D02-CDBA1DBDCF99")] ` +
	`interface IPropertyStore { void GetCount(out uint c); void GetAt(uint i, out PKey k); void GetValue(ref PKey k, out PropVariant v); ` +
	`void SetValue(ref PKey k, ref PropVariant v); void Commit(); } ` +
	`public static void SetAppID(string lnk, string id) { var o = new ShellLink(); ((IPersistFile)o).Load(lnk, 2); ` +
	`var k = new PKey { Fmt = new Guid("9F4C2855-9F79-4B39-A8D0-E1D42DE1D5F3"), Pid = 5 }; ` +
	`var v = new PropVariant { Vt = 31, P = Marshal.StringToCoTaskMemUni(id) }; ` +
	`try { var ps = (IPropertyStore)o; ps.SetValue(ref k, ref v); ps.Commit(); ((IPersistFile)o).Save(lnk, true); } ` +
	`finally { Marshal.FreeCoTaskMem(v.P); } } }`

// shortcutScript writes sc with WScript.Shell (no COM bindings in Go needed), then
// gives it the app's AppUserModelID, so the pinned shortcut and the app's window share
// one taskbar button. That part is best effort: the shortcut works without it.
func shortcutScript(sc Shortcut) string {
	return "$ErrorActionPreference='Stop'; " +
		"New-Item -ItemType Directory -Force -Path (Split-Path -Parent " + psQuote(sc.Path) + ") | Out-Null; " +
		"$s=(New-Object -ComObject WScript.Shell).CreateShortcut(" + psQuote(sc.Path) + "); " +
		"$s.TargetPath=" + psQuote(sc.Target) + "; " +
		"$s.Arguments=" + psQuote(sc.Arguments) + "; " +
		"$s.WorkingDirectory=" + psQuote(sc.WorkDir) + "; " +
		"$s.IconLocation=" + psQuote(sc.Icon) + "; " +
		"$s.Description=" + psQuote(sc.Description) + "; " +
		"$s.WindowStyle=7; $s.Save(); " +
		"try { Add-Type -TypeDefinition " + psQuote(lnkAppIDType) + "; " +
		"[SyreLnk]::SetAppID(" + psQuote(sc.Path) + ", " + psQuote(AppUserModelID) + ") } catch { }; " +
		"try { Add-Type -Namespace SyreShell -Name Notify -MemberDefinition '[DllImport(\"shell32.dll\")] public static extern void SHChangeNotify(int e, uint f, IntPtr i1, IntPtr i2);'; " +
		"[SyreShell.Notify]::SHChangeNotify(0x08000000, 0, [IntPtr]::Zero, [IntPtr]::Zero) } catch { }"
}

// readShortcutScript prints the shortcut's fields, one per line.
func readShortcutScript(path string) string {
	return "$ErrorActionPreference='Stop'; " +
		"$s=(New-Object -ComObject WScript.Shell).CreateShortcut(" + psQuote(path) + "); " +
		"$s.TargetPath; $s.Arguments; $s.WorkingDirectory; $s.IconLocation"
}

func (s *Setup) powershell(ctx context.Context, script string) (string, error) {
	return s.Runner.Run(ctx, "", "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
}

func (s *Setup) shortcutStep(sc Shortcut) *step {
	return &step{
		part: PartLauncher, kind: "shortcut", target: sc.Path,
		check: func(ctx context.Context) (State, string) {
			if _, err := os.Stat(sc.Path); err != nil {
				return Missing, ""
			}
			out, err := s.powershell(ctx, readShortcutScript(sc.Path))
			if err != nil {
				return Outdated, "unreadable"
			}
			got := strings.Split(strings.ReplaceAll(strings.TrimSpace(out), "\r\n", "\n"), "\n")
			want := []string{sc.Target, sc.Arguments, sc.WorkDir, sc.Icon}
			if len(got) != len(want) {
				return Outdated, ""
			}
			for i := range want {
				if !strings.EqualFold(strings.TrimSpace(got[i]), want[i]) {
					return Outdated, ""
				}
			}
			return OK, ""
		},
		apply: func(ctx context.Context) error {
			_, err := s.powershell(ctx, shortcutScript(sc))
			return err
		},
		remove: func(context.Context) error { return removeIfExists(sc.Path) },
		preview: func() string {
			return fmt.Sprintf("Target: %s\nArguments: %s\nStart in: %s\nIcon: %s\n", sc.Target, sc.Arguments, sc.WorkDir, sc.Icon)
		},
	}
}

// UninstallEntry is the Apps & features entry's values.
func (s *Setup) UninstallEntry() map[string]any {
	version := s.Version
	if version == "" {
		version = "0"
	}
	var kb uint32
	for _, p := range []string{s.Bin.FromSyre, s.Bin.FromSyred} {
		if fi, err := os.Stat(p); err == nil {
			kb += uint32(fi.Size() / 1024)
		}
	}
	uninstall := windowsQuote(s.Bin.Syre) + " uninstall"
	return map[string]any{
		"DisplayName":          "Syre",
		"DisplayVersion":       version,
		"Publisher":            "Syre",
		"DisplayIcon":          s.icoPath(),
		"InstallLocation":      s.Layout.BinDir,
		"UninstallString":      uninstall,
		"QuietUninstallString": uninstall,
		"URLInfoAbout":         "https://github.com/BryanSant/syre",
		"NoModify":             uint32(1),
		"NoRepair":             uint32(1),
		"EstimatedSize":        kb,
	}
}

func (s *Setup) registryStep(key string, values func() map[string]any) *step {
	return &step{
		part: PartLauncher, kind: "registry", target: `HKCU\` + key,
		check: func(context.Context) (State, string) {
			if s.Registry == nil {
				return Warn, "no registry"
			}
			have, ok, err := s.Registry.Values(key)
			if err != nil {
				return Warn, err.Error()
			}
			if !ok {
				return Missing, ""
			}
			for k, v := range values() {
				if fmt.Sprint(have[k]) != fmt.Sprint(v) {
					return Outdated, k
				}
			}
			return OK, ""
		},
		apply:  func(context.Context) error { return s.Registry.SetValues(key, values()) },
		remove: func(context.Context) error { return s.Registry.DeleteKey(key) },
		preview: func() string {
			v := values()
			var b strings.Builder
			for _, k := range sortedKeys(v) {
				switch x := v[k].(type) {
				case uint32:
					b.WriteString(k + " = dword:" + strconv.FormatUint(uint64(x), 10) + "\n")
				default:
					b.WriteString(fmt.Sprintf("%s = %q\n", k, x))
				}
			}
			return b.String()
		},
	}
}

// ProtocolKey is the syre:// URL scheme's key (under HKCU).
const ProtocolKey = `Software\Classes\` + URLScheme

// ProtocolKeys are the syre:// scheme's registry keys and values, parent first. The
// command runs the windowless launcher's `syre open` with no "%1": the URL never
// reaches syre.
func (s *Setup) ProtocolKeys() []struct {
	Key    string
	Values map[string]any
} {
	command := `"` + s.conhost() + `" --headless "` + s.Bin.Syre + `" open`
	return []struct {
		Key    string
		Values map[string]any
	}{
		{ProtocolKey, map[string]any{"": "URL:Syre", "URL Protocol": ""}},
		{ProtocolKey + `\DefaultIcon`, map[string]any{"": s.icoPath() + ",0"}},
		{ProtocolKey + `\shell\open\command`, map[string]any{"": command}},
	}
}

// protocolStep registers the syre:// scheme; uninstall deletes its keys, deepest first
// (a registry key with subkeys cannot be deleted).
func (s *Setup) protocolStep() *step {
	return &step{
		part: PartLauncher, kind: "registry", target: `HKCU\` + ProtocolKey,
		check: func(context.Context) (State, string) {
			if s.Registry == nil {
				return Warn, "no registry"
			}
			for i, k := range s.ProtocolKeys() {
				have, ok, err := s.Registry.Values(k.Key)
				if err != nil {
					return Warn, err.Error()
				}
				if !ok {
					if i == 0 {
						return Missing, ""
					}
					return Outdated, k.Key
				}
				for name, v := range k.Values {
					if fmt.Sprint(have[name]) != fmt.Sprint(v) {
						return Outdated, k.Key
					}
				}
			}
			return OK, ""
		},
		apply: func(context.Context) error {
			for _, k := range s.ProtocolKeys() {
				if err := s.Registry.SetValues(k.Key, k.Values); err != nil {
					return err
				}
			}
			return nil
		},
		remove: func(context.Context) error {
			for _, k := range []string{`\shell\open\command`, `\shell\open`, `\shell`, `\DefaultIcon`, ""} {
				if err := s.Registry.DeleteKey(ProtocolKey + k); err != nil {
					return err
				}
			}
			return nil
		},
		preview: func() string {
			var b strings.Builder
			for _, k := range s.ProtocolKeys() {
				b.WriteString(`[HKCU\` + k.Key + "]\n")
				for _, name := range sortedKeys(k.Values) {
					label := name
					if label == "" {
						label = "@"
					}
					b.WriteString(fmt.Sprintf("%s = %q\n", label, k.Values[name]))
				}
			}
			return b.String()
		},
	}
}

func (s *Setup) windowsLauncher() []*step {
	l := s.Layout
	steps := []*step{
		s.fileStep(PartLauncher, s.icoPath(), 0o644, ICO, false),
		s.shortcutStep(s.syreShortcut(filepath.Join(l.StartMenuDir, "Syre.lnk"))),
		s.protocolStep(),
	}
	if s.Opts.DesktopShortcut {
		steps = append(steps, s.shortcutStep(s.syreShortcut(filepath.Join(l.DesktopDir, "Syre.lnk"))))
	} else {
		// Uninstall removes a desktop shortcut an earlier --desktop-shortcut made.
		desk := s.shortcutStep(s.syreShortcut(filepath.Join(l.DesktopDir, "Syre.lnk")))
		desk.removeOnly = true
		desk.check = func(context.Context) (State, string) {
			if _, err := os.Stat(desk.target); err != nil {
				return Missing, ""
			}
			return OK, ""
		}
		steps = append(steps, desk)
	}
	if s.Bin.Managed {
		// The package manager lists Syre in Apps & features itself (winget portable
		// installs do), so an entry an earlier setup made goes.
		reg := s.registryStep(UninstallKey, s.UninstallEntry)
		reg.quiet = true
		reg.check = func(context.Context) (State, string) {
			if s.Registry == nil {
				return OK, ""
			}
			if _, ok, err := s.Registry.Values(UninstallKey); err != nil || !ok {
				return OK, ""
			}
			return Outdated, "remove: " + s.Bin.Package.Manager + " lists Syre in Apps & features"
		}
		reg.apply = reg.remove
		reg.remove = nil
		reg.preview = nil
		return append(steps, reg)
	}
	steps = append(steps, s.registryStep(UninstallKey, s.UninstallEntry))
	return steps
}
