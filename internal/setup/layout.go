package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/pkgmgr"
)

// Layout is where setup puts things for one user on one OS. DefaultLayout fills it for
// the running user; tests build one under a temp dir, for any GOOS.
type Layout struct {
	GOOS string
	Home string
	// BinDir is the stable per-user location of syre and syred: ~/.local/bin,
	// ~/Applications/Syre.app/Contents/MacOS, %LOCALAPPDATA%\Programs\Syre.
	BinDir string
	// ConfigDir is the Syre home (~/.syre, or --home / $SYRE_HOME): local-hub.json,
	// credentials and `syre open`'s logs.
	ConfigDir string
	// HubDir holds the hub's database, tokens, secret key and hub.toml (owner-only),
	// the same directory `syre open` starts a hub in: the Syre home too.
	HubDir string
	// SyredHome is the non-default Syre home setup installs this machine's syred with
	// ("" for ~/.syre). Setup gives both services the same home (SYR-9CXHJ) and records
	// this one in hub.toml as syred_home, since a hub never passes its own home to the
	// syred it manages.
	SyredHome string
	// LogDir holds the hub's log where there is no journal (macOS, Windows):
	// <home>/logs.
	LogDir string
	// SystemdUserDir (Linux) and LaunchAgentsDir (macOS) hold service definitions.
	SystemdUserDir  string
	LaunchAgentsDir string

	// Linux: XDG data home (~/.local/share), for applications/ and icons/, and config
	// home (~/.config), for mimeapps.list.
	DataHome   string
	ConfigHome string
	// macOS: the app bundle, ~/Applications/Syre.app.
	AppDir string
	// macOS: /Applications, where an older copy of Syre.app may linger.
	SystemAppsDir string
	// Windows: the user's Start menu Programs folder and Desktop.
	StartMenuDir string
	DesktopDir   string
	// SystemRoot is %SystemRoot% (conhost.exe for the windowless shortcut).
	SystemRoot string
	// ExtraDataDirs are removed by --purge too: on Windows, %LOCALAPPDATA%\syre (where
	// older versions kept syred's config and logs and the hub task's record).
	ExtraDataDirs []string
}

// Exe is the file name of a program on l.GOOS ("syre" or "syre.exe").
func (l Layout) Exe(name string) string {
	if l.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// HubConfigPath is the hub config setup writes.
func (l Layout) HubConfigPath() string { return filepath.Join(l.HubDir, "hub.toml") }

// ExistingHubConfigPath also finds a hub configured by an older release.
func (l Layout) ExistingHubConfigPath() string {
	return config.LegacyPath(l.HubConfigPath(), filepath.Join(l.HubDir, "hub.yaml"))
}

// HubLogPath is the hub service's log file (unused on Linux: the journal).
func (l Layout) HubLogPath() string { return filepath.Join(l.LogDir, "hub.log") }

// DefaultLayout returns the running user's layout. configDir is the Syre home (or
// $SYRE_CONFIG_DIR).
func DefaultLayout(goos, configDir string) (Layout, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Layout{}, fmt.Errorf("cannot determine your home directory: %v", err)
	}
	l := Layout{GOOS: goos, Home: home, ConfigDir: configDir, HubDir: configDir, LogDir: filepath.Join(configDir, "logs")}
	switch goos {
	case "linux":
		l.BinDir = filepath.Join(home, ".local", "bin")
		l.DataHome = os.Getenv("XDG_DATA_HOME")
		if l.DataHome == "" || !filepath.IsAbs(l.DataHome) {
			l.DataHome = filepath.Join(home, ".local", "share")
		}
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" || !filepath.IsAbs(cfg) {
			cfg = filepath.Join(home, ".config")
		}
		l.ConfigHome = cfg
		l.SystemdUserDir = filepath.Join(cfg, "systemd", "user")
	case "darwin":
		l.AppDir = filepath.Join(home, "Applications", "Syre.app")
		l.SystemAppsDir = "/Applications"
		l.BinDir = filepath.Join(l.AppDir, "Contents", "MacOS")
		l.LaunchAgentsDir = filepath.Join(home, "Library", "LaunchAgents")
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(home, "AppData", "Local")
		}
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		l.BinDir = filepath.Join(local, "Programs", "Syre")
		l.StartMenuDir = filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs")
		l.DesktopDir = filepath.Join(home, "Desktop")
		l.SystemRoot = os.Getenv("SystemRoot")
		if l.SystemRoot == "" {
			l.SystemRoot = `C:\Windows`
		}
		// Where older versions kept syred's config and logs and the hub task's record.
		l.ExtraDataDirs = []string{filepath.Join(local, "syre")}
	default:
		return Layout{}, fmt.Errorf("syre setup is not supported on %s", goos)
	}
	return l, nil
}

// ExtraBinary is an optional companion binary (such as a cross-compiled syred-<os>-<arch>)
// copied alongside syre and syred when present next to self or in a sibling ../dist/ dir.
type ExtraBinary struct {
	From, To string
}

// Binaries says which syre and syred the services and the launcher run, and whether
// setup copies them there.
//
// The default (a downloaded archive, `make build`, install.sh) copies the running syre
// and the syred beside it into Layout.BinDir. A package manager install (Homebrew,
// mise, winget, .deb/.rpm/Arch: internal/pkgmgr) is Managed instead: the package
// manager owns the files and keeps them at a stable path across upgrades, so setup
// neither copies nor removes them and points services and the launcher at that path.
type Binaries struct {
	// Syre and Syred are the paths services and launchers run.
	Syre, Syred string
	// Managed: a package manager owns Syre and Syred.
	Managed bool
	// FromSyre and FromSyred are the files copied to Syre and Syred (not Managed).
	FromSyre, FromSyred string
	// Extra are optional cross-compiled syred-<os>-<arch>[.exe] binaries copied into
	// Layout.BinDir when present next to self or in a sibling ../dist/ directory.
	Extra []ExtraBinary
	// Package is the package manager's install (Managed only).
	Package pkgmgr.Install
}

// DetectManaged reports a package-manager install of self (symlinks resolved) and its
// stable paths. Tests replace it.
var DetectManaged = func(l Layout, self string) (Binaries, bool) {
	e := pkgmgr.SystemEnv()
	e.GOOS, e.Home = l.GOOS, l.Home
	e.LookPath = exec.LookPath
	e.Run = func(name string, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return executil.CommandContext(ctx, name, args...).Run()
	}
	return FromPackage(e, self)
}

// FromPackage is DetectManaged for the package managers e describes.
func FromPackage(e pkgmgr.Env, self string) (Binaries, bool) {
	in, ok := pkgmgr.Detect(e, self)
	if !ok {
		return Binaries{}, false
	}
	return Binaries{Syre: in.Syre, Syred: in.Syred, Managed: true, Package: in}, true
}

// ResolveBinaries decides where the binaries come from and go for self, the running
// syre.
func ResolveBinaries(l Layout, self string) (Binaries, error) {
	if r, err := filepath.EvalSymlinks(self); err == nil {
		self = r
	}
	if b, ok := DetectManaged(l, self); ok {
		b.Managed = true
		return b, nil
	}
	syred := filepath.Join(filepath.Dir(self), l.Exe("syred"))
	if _, err := os.Stat(syred); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Binaries{}, err
		}
		return Binaries{}, fmt.Errorf("%s was not found next to %s. Re-download or reinstall Syre so both binaries are present.", l.Exe("syred"), self)
	}
	return Binaries{
		Syre:      filepath.Join(l.BinDir, l.Exe("syre")),
		Syred:     filepath.Join(l.BinDir, l.Exe("syred")),
		FromSyre:  self,
		FromSyred: syred,
		Extra:     discoverCrossSyred(l.BinDir, filepath.Dir(self)),
	}, nil
}

// crossSyredNames are the cross-compiled daemon binary names `make build-all` writes
// to dist/ and `sshutil.FindSyred` looks for next to syre.
var crossSyredNames = []string{
	"syred-darwin-amd64",
	"syred-darwin-arm64",
	"syred-linux-amd64",
	"syred-linux-arm64",
	"syred-windows-amd64.exe",
	"syred-windows-arm64.exe",
}

// discoverCrossSyred finds any cross-compiled syred binaries next to self (selfDir) or,
// when running from a repo's bin/ directory, in the sibling ../dist/ directory.
func discoverCrossSyred(binDir, selfDir string) []ExtraBinary {
	dirs := []string{selfDir}
	if strings.EqualFold(filepath.Base(selfDir), "bin") {
		dirs = append(dirs, filepath.Join(filepath.Dir(selfDir), "dist"))
	}
	var out []ExtraBinary
	for _, name := range crossSyredNames {
		for _, d := range dirs {
			src := filepath.Join(d, name)
			if fi, err := os.Stat(src); err == nil && fi.Mode().IsRegular() {
				out = append(out, ExtraBinary{
					From: src,
					To:   filepath.Join(binDir, name),
				})
				break
			}
		}
	}
	return out
}

// onPath reports whether dir is an entry of the PATH value (case-insensitive on Windows).
func onPath(goos, path, dir string) bool {
	sep := string(os.PathListSeparator)
	if goos == "windows" {
		sep = ";"
	}
	clean := func(s string) string {
		s = strings.TrimRight(strings.TrimSpace(s), `/\`)
		if goos == "windows" {
			s = strings.ToLower(s)
		}
		return s
	}
	want := clean(dir)
	for _, p := range strings.Split(path, sep) {
		if clean(p) == want && want != "" {
			return true
		}
	}
	return false
}
