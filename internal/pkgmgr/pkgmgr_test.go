package pkgmgr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The running system's Env asks the package databases, so self-update recognizes a
// .deb, .rpm or Arch install (selfupdate.DetectPackage) instead of overwriting /usr/bin.
func TestSystemEnvQueriesSystemPackages(t *testing.T) {
	e := SystemEnv()
	if e.Run == nil || e.LookPath == nil {
		t.Fatal("SystemEnv has no owner queries: system packages are never recognized")
	}
}

// touch creates the files (and their directories).
func touch(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("binary"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// both creates syre and syred (with the extension of goos) in dir.
func both(t *testing.T, goos, dir string) {
	t.Helper()
	e := Env{GOOS: goos}
	touch(t, filepath.Join(dir, e.exe("syre")), filepath.Join(dir, e.exe("syred")))
}

func env(goos, home string, vars map[string]string) Env {
	return Env{GOOS: goos, Home: home, Getenv: func(k string) string { return vars[k] }}
}

func TestHomebrewCask(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "opt", "homebrew")
	ver := filepath.Join(prefix, "Caskroom", "syre", "1.2.3")
	both(t, "darwin", ver)
	both(t, "darwin", filepath.Join(prefix, "bin")) // the cask's binary links
	in, ok := Detect(env("darwin", "/Users/a", nil), filepath.Join(ver, "syre"))
	if !ok || in.Manager != Homebrew || in.Warning != "" {
		t.Fatalf("%+v %v", in, ok)
	}
	if in.Syre != filepath.Join(prefix, "bin", "syre") || in.Syred != filepath.Join(prefix, "bin", "syred") {
		t.Errorf("stable paths %+v", in)
	}
	if in.Dir != ver || !strings.HasSuffix(in.Remove, "brew uninstall --cask syre") {
		t.Errorf("%+v", in)
	}
}

func TestHomebrewFormulaOnLinux(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "home", "linuxbrew", ".linuxbrew")
	ver := filepath.Join(prefix, "Cellar", "syre", "1.2.3", "bin")
	both(t, "linux", ver)
	both(t, "linux", filepath.Join(prefix, "bin"))
	in, ok := Detect(env("linux", "/home/a", nil), filepath.Join(ver, "syred"))
	if !ok || in.Manager != Homebrew || in.Syred != filepath.Join(prefix, "bin", "syred") {
		t.Fatalf("%+v %v", in, ok)
	}
	if !strings.HasSuffix(in.Upgrade, "brew upgrade syre") {
		t.Errorf("upgrade %q", in.Upgrade)
	}
}

func TestHomebrewUnlinkedWarns(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "usr", "local")
	ver := filepath.Join(prefix, "Cellar", "syre", "1.2.3", "bin")
	both(t, "darwin", ver)
	in, ok := Detect(env("darwin", "/Users/a", nil), filepath.Join(ver, "syre"))
	if !ok || in.Warning == "" || in.Syre != filepath.Join(ver, "syre") {
		t.Fatalf("%+v %v", in, ok)
	}
	if got := StableSyred(env("darwin", "/Users/a", nil), filepath.Join(ver, "syred")); got != filepath.Join(ver, "syred") {
		t.Errorf("StableSyred without a link = %s", got)
	}
}

func TestMiseShims(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, ".local", "share", "mise")
	ver := filepath.Join(data, "installs", "github-bryan-sant-syre", "1.2.3")
	both(t, "linux", ver)
	both(t, "linux", filepath.Join(data, "shims"))
	// What mise 2026.11 writes beside the versions.
	backend := "short = \"github:BryanSant/syre\"\nfull = \"github:BryanSant/syre\"\nexplicit_backend = true\n"
	if err := os.WriteFile(filepath.Join(data, "installs", "github-bryan-sant-syre", ".mise.backend.toml"), []byte(backend), 0o644); err != nil {
		t.Fatal(err)
	}
	in, ok := Detect(env("linux", home, nil), filepath.Join(ver, "syre"))
	if !ok || in.Manager != Mise || in.Warning != "" {
		t.Fatalf("%+v %v", in, ok)
	}
	if in.Syre != filepath.Join(data, "shims", "syre") || in.Syred != filepath.Join(data, "shims", "syred") {
		t.Errorf("%+v", in)
	}
	if in.Upgrade != "mise upgrade github:BryanSant/syre" || in.Remove != "mise uninstall github:BryanSant/syre" {
		t.Errorf("upgrade %q", in.Upgrade)
	}
	if got := StableSyred(env("linux", home, nil), filepath.Join(ver, "syred")); got != filepath.Join(data, "shims", "syred") {
		t.Errorf("StableSyred = %s", got)
	}
}

func TestMiseDataDirAndNoShims(t *testing.T) {
	data := filepath.Join(t.TempDir(), "mise-data")
	ver := filepath.Join(data, "installs", "aqua-bryansant-syre", "1.2.3")
	both(t, "darwin", ver)
	in, ok := Detect(env("darwin", "/Users/a", map[string]string{"MISE_DATA_DIR": data}), filepath.Join(ver, "syre"))
	if !ok || in.Manager != Mise || in.Warning == "" || in.Syre != filepath.Join(ver, "syre") {
		t.Fatalf("%+v %v", in, ok)
	}
	if in.Remove != "mise uninstall aqua-bryansant-syre" { // no .mise.backend.toml: the dir name
		t.Errorf("remove %q", in.Remove)
	}
}

func TestMiseWindows(t *testing.T) {
	local := t.TempDir()
	data := filepath.Join(local, "mise")
	ver := filepath.Join(data, "installs", "github-bryansant-syre", "1.2.3")
	both(t, "windows", ver)
	both(t, "windows", filepath.Join(data, "shims"))
	in, ok := Detect(env("windows", `C:\Users\a`, map[string]string{"LOCALAPPDATA": local}), filepath.Join(ver, "syre.exe"))
	if !ok || in.Manager != Mise || in.Syre != filepath.Join(data, "shims", "syre.exe") {
		t.Fatalf("%+v %v", in, ok)
	}
}

func TestWingetPortable(t *testing.T) {
	local := filepath.Join(t.TempDir(), "AppData", "Local")
	pkg := filepath.Join(local, "Microsoft", "WinGet", "Packages", "Syre.Syre_Microsoft.Winget.Source_8wekyb3d8bbwe")
	both(t, "windows", pkg)
	links := filepath.Join(local, "Microsoft", "WinGet", "Links")
	both(t, "windows", links)
	in, ok := Detect(env("windows", `C:\Users\a`, nil), filepath.Join(pkg, "syre.exe"))
	if !ok || in.Manager != Winget || in.Warning != "" {
		t.Fatalf("%+v %v", in, ok)
	}
	if in.Syre != filepath.Join(links, "syre.exe") || in.Syred != filepath.Join(links, "syred.exe") {
		t.Errorf("%+v", in)
	}
	if in.Upgrade != "winget upgrade --id Syre.Syre" || in.Remove != "winget uninstall --id Syre.Syre" {
		t.Errorf("%+v", in)
	}
	// Not on another OS.
	if _, ok := Detect(env("linux", "/home/a", nil), filepath.Join(pkg, "syre.exe")); ok {
		t.Error("winget on linux")
	}
}

func TestWingetMachineScopeWithoutLinks(t *testing.T) {
	pf := filepath.Join(t.TempDir(), "Program Files")
	pkg := filepath.Join(pf, "WinGet", "Packages", "Syre.Syre_Microsoft.Winget.Source_8wekyb3d8bbwe")
	both(t, "windows", pkg)
	in, ok := Detect(env("windows", `C:\Users\a`, nil), filepath.Join(pkg, "syre.exe"))
	if !ok || in.Warning == "" || in.Syre != filepath.Join(pkg, "syre.exe") {
		t.Fatalf("%+v %v", in, ok)
	}
}

// systemEnv fakes /usr/bin owned by manager's query tool.
func systemEnv(t *testing.T, owner string) (Env, *[]string) {
	root := t.TempDir()
	e := Env{GOOS: "linux", Home: "/home/a", SystemBinDir: filepath.Join(root, "usr", "bin"), SystemAppsDir: filepath.Join(root, "usr", "share", "applications")}
	both(t, "linux", e.SystemBinDir)
	var calls []string
	e.LookPath = func(name string) (string, error) {
		if name == "dpkg-query" || name == "rpm" || name == "pacman" {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	e.Run = func(name string, args ...string) error {
		calls = append(calls, filepath.Base(name)+" "+strings.Join(args, " "))
		if filepath.Base(name) == owner {
			return nil
		}
		return errors.New("not owned")
	}
	return e, &calls
}

func TestSystemPackages(t *testing.T) {
	for tool, manager := range map[string]string{"dpkg-query": Dpkg, "rpm": RPM, "pacman": Pacman} {
		t.Run(manager, func(t *testing.T) {
			e, calls := systemEnv(t, tool)
			touch(t, filepath.Join(e.SystemAppsDir, "syre.desktop"))
			in, ok := Detect(e, filepath.Join(e.SystemBinDir, "syre"))
			if !ok || in.Manager != manager {
				t.Fatalf("%+v %v (%v)", in, ok, *calls)
			}
			if in.Syre != filepath.Join(e.SystemBinDir, "syre") || in.Syred != filepath.Join(e.SystemBinDir, "syred") {
				t.Errorf("%+v", in)
			}
			if in.DesktopFile != filepath.Join(e.SystemAppsDir, "syre.desktop") {
				t.Errorf("desktop %q", in.DesktopFile)
			}
			if !strings.Contains(strings.Join(*calls, "\n"), filepath.Join(e.SystemBinDir, "syre")) {
				t.Errorf("queries %v", *calls)
			}
		})
	}
}

func TestSystemPackageWithoutDesktopFile(t *testing.T) {
	e, _ := systemEnv(t, "pacman")
	in, ok := Detect(e, filepath.Join(e.SystemBinDir, "syre"))
	if !ok || in.DesktopFile != "" {
		t.Fatalf("%+v %v", in, ok)
	}
}

func TestUnownedUsrBinIsNotManaged(t *testing.T) {
	e, _ := systemEnv(t, "nobody")
	if in, ok := Detect(e, filepath.Join(e.SystemBinDir, "syre")); ok {
		t.Fatalf("unowned /usr/bin/syre is managed: %+v", in)
	}
	// Without owner queries (StableSyred), /usr/bin is never asked about.
	e.Run = nil
	if _, ok := Detect(e, filepath.Join(e.SystemBinDir, "syre")); ok {
		t.Fatal("detected without Run")
	}
}

func TestPlainInstallsAreNotManaged(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, "Applications", "Syre.app", "Contents", "MacOS"),
		filepath.Join(home, "src", "syre", "bin"),
		filepath.Join(home, "Cellar"), // a directory named Cellar is not a keg
	} {
		both(t, "linux", dir)
		e := env("linux", home, nil)
		if in, ok := Detect(e, filepath.Join(dir, "syre")); ok {
			t.Errorf("%s: managed %+v", dir, in)
		}
		if got := StableSyred(e, filepath.Join(dir, "syred")); got != filepath.Join(dir, "syred") {
			t.Errorf("StableSyred(%s) = %s", dir, got)
		}
	}
}
