// Package pkgmgr recognizes a syre or syred that a package manager installed: Homebrew
// (formula or cask), mise, winget (portable) or a system package (.deb, .rpm, Arch).
// Such a binary lives in a versioned directory the package manager replaces on
// upgrade, so whatever runs it later (logon services, the launcher, syred's own
// service) must use the package manager's stable path instead: $(brew --prefix)/bin,
// the mise shims, the winget alias in WinGet\Links, or /usr/bin.
//
// `syre setup` uses it to keep its hands off the binaries (SYR-8JGT1, SYR-W6RDS,
// SYR-73XXN, SYR-B63CR) and `syred install` to register the stable path, not the
// versioned one it resolved its own symlink to.
package pkgmgr

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

// Package managers Detect recognizes.
const (
	Homebrew = "Homebrew"
	Mise     = "mise"
	Winget   = "winget"
	Dpkg     = "dpkg"
	RPM      = "rpm"
	Pacman   = "pacman"
)

// Install is a package-manager install of syre and syred.
type Install struct {
	// Manager is the package manager (Homebrew, mise, ...).
	Manager string
	// Syre and Syred are the stable paths that survive upgrades.
	Syre, Syred string
	// Dir is where the binaries really are (a versioned directory, or Syre's dir).
	Dir string
	// DesktopFile is the launcher the package ships ("" when it ships none).
	DesktopFile string
	// Upgrade and Remove are the commands that upgrade and remove the package.
	Upgrade, Remove string
	// Warning: there is no stable path, so the services run Dir's binaries and setup
	// must run again after an upgrade.
	Warning string
}

// Env is what Detect looks at. SystemEnv is the running system's; tests fake it.
type Env struct {
	GOOS   string
	Home   string
	Getenv func(string) string
	// Run runs a package owner query (dpkg-query -S, rpm -qf, pacman -Qqo) and
	// reports whether it succeeded. Nil: system packages are not checked.
	Run func(name string, args ...string) error
	// LookPath finds the package owner query tools.
	LookPath func(string) (string, error)
	// SystemBinDir and SystemAppsDir are /usr/bin and /usr/share/applications.
	SystemBinDir, SystemAppsDir string
}

// SystemEnv is the running system's Env, owner queries included, so a .deb, .rpm or
// Arch install is recognized.
func SystemEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{
		GOOS:          runtime.GOOS,
		Home:          home,
		Getenv:        os.Getenv,
		Run:           runQuery,
		LookPath:      exec.LookPath,
		SystemBinDir:  "/usr/bin",
		SystemAppsDir: "/usr/share/applications",
	}
}

// runQuery runs a package owner query, bounded so a wedged package database cannot
// stall setup or an update.
func runQuery(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return executil.CommandContext(ctx, name, args...).Run()
}

func (e Env) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

func (e Env) exe(name string) string {
	if e.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// Detect reports whether self (a syre or syred binary, symlinks resolved) belongs to
// a package manager, and the stable paths of syre and syred.
func Detect(e Env, self string) (Install, bool) {
	if abs, err := filepath.Abs(self); err == nil {
		self = abs
	}
	dir := filepath.Dir(self)
	for _, d := range []func(Env, string) (Install, bool){homebrew, mise, winget, systemPackage} {
		if in, ok := d(e, dir); ok {
			in.Dir = dir
			return in, true
		}
	}
	return Install{}, false
}

// StableSyred is the path `syred install` registers for exe, syred's own resolved
// path: the package manager's stable syred when exe is a package install, else exe.
func StableSyred(e Env, exe string) string {
	e.Run = nil // a system package's /usr/bin is stable already
	if in, ok := Detect(e, exe); ok && in.Warning == "" {
		return in.Syred
	}
	return exe
}

// parts splits a path into its elements.
func parts(p string) []string {
	p = filepath.ToSlash(filepath.Clean(p))
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

// join is the first n elements of p's parts as a path again.
func join(p string, n int) string {
	ps := parts(p)
	j := strings.Join(ps[:n], "/")
	if strings.HasPrefix(filepath.ToSlash(p), "/") {
		j = "/" + j
	}
	return filepath.FromSlash(j)
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// stable is the Install for binaries in binDir, or, when binDir lacks them, one that
// runs those in dir with a warning.
func stable(e Env, manager, binDir, dir, why string) Install {
	in := Install{Manager: manager, Syre: filepath.Join(binDir, e.exe("syre")), Syred: filepath.Join(binDir, e.exe("syred"))}
	if !isFile(in.Syre) || !isFile(in.Syred) {
		in.Syre, in.Syred = filepath.Join(dir, e.exe("syre")), filepath.Join(dir, e.exe("syred"))
		in.Warning = why
	}
	return in
}

// homebrew: <prefix>/Cellar/<formula>/<version>/bin/syre (a formula) or
// <prefix>/Caskroom/<cask>/<version>/syre (a cask); both link <prefix>/bin/syre.
func homebrew(e Env, dir string) (Install, bool) {
	if e.GOOS == "windows" {
		return Install{}, false
	}
	ps := parts(dir)
	for i := len(ps) - 3; i >= 0; i-- {
		kind := ps[i]
		if kind != "Cellar" && kind != "Caskroom" {
			continue
		}
		prefix, name := join(dir, i), ps[i+1]
		in := stable(e, Homebrew, filepath.Join(prefix, "bin"), dir,
			"no syre and syred in "+filepath.Join(prefix, "bin")+" (brew link "+name+"?): the services run this version; run `syre setup` again after `brew upgrade`")
		brew := filepath.Join(prefix, "bin", "brew")
		if kind == "Caskroom" {
			in.Upgrade, in.Remove = brew+" upgrade --cask "+name, brew+" uninstall --cask "+name
		} else {
			in.Upgrade, in.Remove = brew+" upgrade "+name, brew+" uninstall "+name
		}
		return in, true
	}
	return Install{}, false
}

// miseDataDirs are where mise may keep its installs and shims.
func miseDataDirs(e Env) []string {
	var dirs []string
	if d := e.getenv("MISE_DATA_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	if e.GOOS == "windows" {
		if d := e.getenv("LOCALAPPDATA"); d != "" {
			dirs = append(dirs, filepath.Join(d, "mise"))
		}
	}
	if d := e.getenv("XDG_DATA_HOME"); d != "" && filepath.IsAbs(d) {
		dirs = append(dirs, filepath.Join(d, "mise"))
	}
	if e.Home != "" {
		dirs = append(dirs, filepath.Join(e.Home, ".local", "share", "mise"))
	}
	return dirs
}

// mise: <data>/installs/<tool>/<version>/syre, with shims in <data>/shims. The shims
// run the version mise's config selects, so they keep working after `mise upgrade`.
func mise(e Env, dir string) (Install, bool) {
	for _, data := range miseDataDirs(e) {
		installs := filepath.Join(data, "installs")
		rel, err := filepath.Rel(installs, dir)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		tool := parts(rel)[0]
		in := stable(e, Mise, filepath.Join(data, "shims"), dir,
			"no syre and syred shims in "+filepath.Join(data, "shims")+" (mise reshim?): the services run this version; run `syre setup` again after `mise upgrade`")
		name := miseToolName(filepath.Join(installs, tool))
		in.Upgrade, in.Remove = "mise upgrade "+name, "mise uninstall "+name
		return in, true
	}
	return Install{}, false
}

// miseToolName is the name of the tool installed in dir (<data>/installs/<tool>), as
// mise records it in .mise.backend.toml (short = "github:BryanSant/syre"); the
// directory name itself (github-bryan-sant-syre) is not reversible.
func miseToolName(dir string) string {
	if b, err := os.ReadFile(filepath.Join(dir, ".mise.backend.toml")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "short" {
				if v = strings.Trim(strings.TrimSpace(v), `"'`); v != "" {
					return v
				}
			}
		}
	}
	return filepath.Base(dir)
}

// winget: a portable package is unpacked into <root>\WinGet\Packages\<id>_<source>\
// and its commands are aliases (symlinks) in <root>\WinGet\Links, which is on PATH.
// <root> is %LOCALAPPDATA%\Microsoft for a user install, %ProgramFiles% for a machine
// one.
func winget(e Env, dir string) (Install, bool) {
	if e.GOOS != "windows" {
		return Install{}, false
	}
	ps := parts(dir)
	for i := 0; i+2 < len(ps); i++ {
		if !strings.EqualFold(ps[i], "WinGet") || !strings.EqualFold(ps[i+1], "Packages") {
			continue
		}
		pkg := ps[i+2]
		id := pkg
		if j := strings.LastIndex(pkg, "_"); j > 0 {
			id = pkg[:j]
		}
		if j := strings.LastIndex(id, "_"); j > 0 {
			// <id>_<source>: the source itself contains an underscore
			// (Microsoft.Winget.Source_8wekyb3d8bbwe).
			id = id[:j]
		}
		in := stable(e, Winget, filepath.Join(join(dir, i+1), "Links"), dir,
			"no syre.exe and syred.exe aliases in WinGet\\Links: the services run this version; run `syre setup` again after `winget upgrade`")
		in.Upgrade, in.Remove = "winget upgrade --id "+id, "winget uninstall --id "+id
		return in, true
	}
	return Install{}, false
}

// systemPackage: /usr/bin/syre owned by a .deb, .rpm or Arch package.
func systemPackage(e Env, dir string) (Install, bool) {
	if e.GOOS != "linux" || e.Run == nil || e.SystemBinDir == "" || filepath.Clean(dir) != filepath.Clean(e.SystemBinDir) {
		return Install{}, false
	}
	syre := filepath.Join(e.SystemBinDir, "syre")
	queries := []struct {
		manager, tool string
		args          []string
		upgrade       string
		remove        string
	}{
		{Dpkg, "dpkg-query", []string{"-S", syre}, "sudo apt upgrade syre", "sudo apt remove syre"},
		{RPM, "rpm", []string{"-qf", syre}, "sudo dnf upgrade syre", "sudo dnf remove syre"},
		{Pacman, "pacman", []string{"-Qqo", syre}, "sudo pacman -Syu", "sudo pacman -R syre"},
	}
	for _, q := range queries {
		tool := q.tool
		if e.LookPath != nil {
			p, err := e.LookPath(q.tool)
			if err != nil {
				continue
			}
			tool = p
		}
		if e.Run(tool, q.args...) != nil {
			continue
		}
		in := Install{Manager: q.manager, Syre: syre, Syred: filepath.Join(e.SystemBinDir, "syred"), Upgrade: q.upgrade, Remove: q.remove}
		if desktop := filepath.Join(e.SystemAppsDir, "syre.desktop"); e.SystemAppsDir != "" && isFile(desktop) {
			in.DesktopFile = desktop
		}
		return in, true
	}
	return Install{}, false
}
