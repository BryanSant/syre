package setup

import (
	"bytes"
	"context"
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

// pathStep makes sure BinDir is on PATH: on Windows it adds it to the user's Path; on
// Linux and macOS it warns (a shell profile is the user's to edit).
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
	return &step{
		part: PartPath, kind: "path", target: dir,
		check: func(context.Context) (State, string) {
			if onPath(s.Layout.GOOS, s.PATH, dir) {
				return OK, ""
			}
			hint := fmt.Sprintf("not on your PATH; add it to use syre in a terminal: export PATH=%q:$PATH", dir)
			if s.Layout.GOOS == "darwin" {
				hint = fmt.Sprintf("not on your PATH; to use syre in a terminal, add it or run: ln -s %q /usr/local/bin/syre", s.Bin.Syre)
			}
			return Warn, hint
		},
	}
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

// DesktopEntry renders syre.desktop.
func DesktopEntry(syre string) []byte {
	return []byte(`[Desktop Entry]
Type=Application
Version=1.5
Name=Syre
GenericName=Agent control plane
Comment=Run and watch coding agents on your machines
Exec=` + desktopQuote(syre) + ` open
TryExec=` + syre + `
Icon=syre
Terminal=false
Categories=Development;
Keywords=agents;claude;codex;
StartupNotify=false
X-Syre-Generated=syre setup
`)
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
		s.commandStep(PartLauncher, "update-desktop-database", s.applicationsDir()),
		s.commandStep(PartLauncher, "gtk-update-icon-cache", "-f", "-t", s.iconTheme()),
		s.commandStep(PartLauncher, "xdg-desktop-menu", "forceupdate"),
	)
	return steps
}

// --- macOS: ~/Applications/Syre.app ---

// InfoPlist renders Syre.app's Info.plist.
func InfoPlist(version string) []byte {
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	if version == "" {
		version = "0"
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
  <key>CFBundleVersion</key>
  <string>` + esc(version) + `</string>
  <key>LSApplicationCategoryType</key>
  <string>public.app-category.developer-tools</string>
  <key>LSMinimumSystemVersion</key>
  <string>11.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
`)
}

// MacLauncherName is Syre.app's executable. Not "Syre": the default macOS file system
// ignores case, so it would be the syre binary beside it.
const MacLauncherName = "syre-launcher"

// MacLauncherScript is Syre.app's executable: it runs the syre beside it.
func MacLauncherScript() []byte {
	return []byte("#!/bin/sh\n# Syre.app's launcher, written by `syre setup`: open Syre, starting it if needed.\n" +
		"exec \"$(dirname \"$0\")/syre\" open\n")
}

func (s *Setup) macLauncher() []*step {
	app := s.Layout.AppDir
	steps := []*step{
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "Info.plist"), 0o644, func() []byte { return InfoPlist(s.Version) }, true),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "PkgInfo"), 0o644, func() []byte { return []byte("APPL????") }, true),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "Resources", "Syre.icns"), 0o644, ICNS, false),
		s.fileStep(PartLauncher, filepath.Join(app, "Contents", "MacOS", MacLauncherName), 0o755, MacLauncherScript, true),
	}
	if s.Bin.Managed {
		// The binaries live elsewhere: the launcher runs the managed syre.
		steps[3] = s.fileStep(PartLauncher, filepath.Join(app, "Contents", "MacOS", MacLauncherName), 0o755, func() []byte {
			return []byte("#!/bin/sh\nexec " + shQuote(s.Bin.Syre) + " open\n")
		}, true)
	}
	steps = append(steps, s.commandStep(PartLauncher, lsregister, "-f", app))
	return steps
}

func shQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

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

// syreShortcut is the windowless launcher: conhost --headless hosts syre's console
// without showing a window (the way syred's logon task runs).
func (s *Setup) syreShortcut(path string) Shortcut {
	return Shortcut{
		Path:        path,
		Target:      s.conhost(),
		Arguments:   "--headless " + windowsQuote(s.Bin.Syre) + " open",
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

// shortcutScript writes sc with WScript.Shell (no COM bindings in Go needed).
func shortcutScript(sc Shortcut) string {
	return "$ErrorActionPreference='Stop'; " +
		"New-Item -ItemType Directory -Force -Path (Split-Path -Parent " + psQuote(sc.Path) + ") | Out-Null; " +
		"$s=(New-Object -ComObject WScript.Shell).CreateShortcut(" + psQuote(sc.Path) + "); " +
		"$s.TargetPath=" + psQuote(sc.Target) + "; " +
		"$s.Arguments=" + psQuote(sc.Arguments) + "; " +
		"$s.WorkingDirectory=" + psQuote(sc.WorkDir) + "; " +
		"$s.IconLocation=" + psQuote(sc.Icon) + "; " +
		"$s.Description=" + psQuote(sc.Description) + "; " +
		"$s.WindowStyle=7; $s.Save()"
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

func (s *Setup) windowsLauncher() []*step {
	l := s.Layout
	steps := []*step{
		s.fileStep(PartLauncher, s.icoPath(), 0o644, ICO, false),
		s.shortcutStep(s.syreShortcut(filepath.Join(l.StartMenuDir, "Syre.lnk"))),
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
