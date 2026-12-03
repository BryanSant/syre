package openeditor

import (
	"github.com/BryanSant/syre/internal/executil"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Editor detection (SYR-5P4BG). With no editor configured, "Open in editor" uses the
// first editor of this table that is installed, and only then the OS default app (which
// lands in TextEdit, Notepad or GNOME Text Editor). Detection never relies on PATH
// alone: Syre.app, launchd, the Windows service and systemd user services all run with a
// minimal PATH, so each editor is also looked for where its installer puts it.

// Editor is one editor Syre knows how to start.
type Editor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// args follow the program; {path} and {line} are substituted inside each.
	args []string
	// remote, when set, is the argv after the program that opens path on an SSH host
	// (SYR-M49TC); path is in the remote machine's own form (remotePath).
	remote func(host, path string, line int) []string
	// remoteExt, when set, names extension folder prefixes one of which must be
	// installed for remote to work (VS Code's Remote-SSH), under extDirs (home-relative).
	remoteExt []string
	extDirs   []string

	// macOS: bundle IDs (for Spotlight), app bundle names looked for in /Applications
	// and ~/Applications, and the program inside the bundle.
	macBundleIDs []string
	macApps      []string
	macBin       string
	// Windows: candidate program paths; %VAR% are expanded and * globs match.
	winPaths []string
	// Linux and the BSDs: program names looked up on PATH and in well-known folders,
	// and extra absolute (or ~/) candidate paths.
	unixNames []string
	unixPaths []string
}

// Installed is an editor found on this machine.
type Installed struct {
	Editor
	// Program is the absolute path started (never a shell or a .cmd wrapper).
	Program string `json:"program"`
}

// CanRemote reports whether the editor can open a file on an SSH host as installed here.
func (e Installed) CanRemote(home string) bool {
	if e.remote == nil {
		return false
	}
	if len(e.remoteExt) == 0 {
		return true
	}
	for _, d := range e.extDirs {
		entries, err := os.ReadDir(filepath.Join(home, d))
		if err != nil {
			continue
		}
		for _, ent := range entries {
			name := strings.ToLower(ent.Name())
			for _, p := range e.remoteExt {
				if strings.HasPrefix(name, p) {
					return true
				}
			}
		}
	}
	return false
}

func vscodeRemote(host, path string, line int) []string {
	return []string{"--remote", "ssh-remote+" + host, "-g", path + ":" + strconv.Itoa(line)}
}

func nvimRemote(host, path string, line int) []string {
	// netrw: scp://host//abs/path (the doubled slash makes the path absolute).
	return []string{"--", "+" + strconv.Itoa(line), "scp://" + host + "/" + path}
}

func jetbrains(id, name, bin string, macApps []string, winGlob string) Editor {
	return Editor{
		ID: id, Name: name,
		args:      []string{"--line", "{line}", "{path}"},
		macApps:   macApps,
		macBin:    "Contents/MacOS/" + bin,
		winPaths:  []string{`%LOCALAPPDATA%\Programs\` + winGlob + `\bin\` + bin + `64.exe`, `%ProgramFiles%\JetBrains\` + winGlob + `*\bin\` + bin + `64.exe`},
		unixNames: []string{bin},
		unixPaths: []string{"~/.local/share/JetBrains/Toolbox/scripts/" + bin, "/snap/bin/" + bin},
	}
}

// Editors is every editor Syre knows, in the order "Automatic" prefers them.
var Editors = []Editor{
	{
		ID: "vscode", Name: "Visual Studio Code",
		args:         []string{"-g", "{path}:{line}"},
		remote:       vscodeRemote,
		remoteExt:    []string{"ms-vscode-remote.remote-ssh-"},
		extDirs:      []string{".vscode/extensions"},
		macBundleIDs: []string{"com.microsoft.VSCode"},
		macApps:      []string{"Visual Studio Code.app"},
		macBin:       "Contents/Resources/app/bin/code",
		winPaths:     []string{`%LOCALAPPDATA%\Programs\Microsoft VS Code\Code.exe`, `%ProgramFiles%\Microsoft VS Code\Code.exe`},
		unixNames:    []string{"code", "com.visualstudio.code"},
		unixPaths:    []string{"/usr/share/code/bin/code"},
	},
	{
		ID: "cursor", Name: "Cursor",
		args:         []string{"-g", "{path}:{line}"},
		remote:       vscodeRemote, // Cursor ships its own Remote-SSH
		macBundleIDs: []string{"com.todesktop.230313mzl4w4u92"},
		macApps:      []string{"Cursor.app"},
		macBin:       "Contents/Resources/app/bin/cursor",
		winPaths:     []string{`%LOCALAPPDATA%\Programs\cursor\Cursor.exe`, `%LOCALAPPDATA%\Programs\Cursor\Cursor.exe`},
		unixNames:    []string{"cursor"},
		unixPaths:    []string{"~/Applications/cursor.AppImage", "/opt/cursor/cursor"},
	},
	{
		ID: "notepadpp", Name: "Notepad++",
		args:     []string{"-n{line}", "{path}"},
		winPaths: []string{`%ProgramFiles%\Notepad++\notepad++.exe`, `%ProgramFiles(x86)%\Notepad++\notepad++.exe`},
	},
	{
		ID: "neovide", Name: "Neovide",
		args:         []string{"--", "+{line}", "{path}"},
		remote:       nvimRemote,
		macBundleIDs: []string{"com.neovide.neovide"},
		macApps:      []string{"Neovide.app"},
		macBin:       "Contents/MacOS/neovide",
		winPaths:     []string{`%ProgramFiles%\Neovide\neovide.exe`, `%LOCALAPPDATA%\Programs\Neovide\neovide.exe`, `%USERPROFILE%\scoop\apps\neovide\current\neovide.exe`},
		unixNames:    []string{"neovide", "dev.neovide.neovide"},
	},
	{
		ID: "nvim-qt", Name: "Neovim Qt",
		args:      []string{"--", "+{line}", "{path}"},
		remote:    nvimRemote,
		winPaths:  []string{`%ProgramFiles%\Neovim\bin\nvim-qt.exe`, `%USERPROFILE%\scoop\apps\neovim-qt\current\bin\nvim-qt.exe`},
		unixNames: []string{"nvim-qt"},
	},
	{
		ID: "sublime", Name: "Sublime Text",
		args:         []string{"{path}:{line}"},
		macBundleIDs: []string{"com.sublimetext.4", "com.sublimetext.3"},
		macApps:      []string{"Sublime Text.app"},
		macBin:       "Contents/SharedSupport/bin/subl",
		winPaths:     []string{`%ProgramFiles%\Sublime Text\subl.exe`, `%ProgramFiles%\Sublime Text 3\subl.exe`},
		unixNames:    []string{"subl", "com.sublimetext.three"},
		unixPaths:    []string{"/opt/sublime_text/sublime_text"},
	},
	{
		ID: "zed", Name: "Zed",
		args: []string{"{path}:{line}"},
		remote: func(host, path string, _ int) []string {
			return []string{"ssh://" + host + path}
		},
		macBundleIDs: []string{"dev.zed.Zed"},
		macApps:      []string{"Zed.app"},
		macBin:       "Contents/MacOS/cli",
		winPaths:     []string{`%LOCALAPPDATA%\Programs\Zed\bin\zed.exe`, `%LOCALAPPDATA%\Programs\Zed\Zed.exe`},
		unixNames:    []string{"zed", "zeditor", "dev.zed.Zed"},
		unixPaths:    []string{"~/.local/bin/zed"},
	},
	jetbrains("idea", "IntelliJ IDEA", "idea", []string{"IntelliJ IDEA.app", "IntelliJ IDEA Ultimate.app", "IntelliJ IDEA CE.app"}, "IntelliJ IDEA*"),
	jetbrains("goland", "GoLand", "goland", []string{"GoLand.app"}, "GoLand*"),
	jetbrains("pycharm", "PyCharm", "pycharm", []string{"PyCharm.app", "PyCharm Professional Edition.app", "PyCharm CE.app", "PyCharm Community Edition.app"}, "PyCharm*"),
	jetbrains("webstorm", "WebStorm", "webstorm", []string{"WebStorm.app"}, "WebStorm*"),
	jetbrains("rustrover", "RustRover", "rustrover", []string{"RustRover.app"}, "RustRover*"),
	jetbrains("clion", "CLion", "clion", []string{"CLion.app"}, "CLion*"),
	jetbrains("rider", "Rider", "rider", []string{"Rider.app"}, "JetBrains Rider*"),
	jetbrains("phpstorm", "PhpStorm", "phpstorm", []string{"PhpStorm.app"}, "PhpStorm*"),
	jetbrains("rubymine", "RubyMine", "rubymine", []string{"RubyMine.app"}, "RubyMine*"),
	{
		ID: "windsurf", Name: "Windsurf",
		args:         []string{"-g", "{path}:{line}"},
		remote:       vscodeRemote, // Windsurf ships its own Remote-SSH
		macBundleIDs: []string{"com.exafunction.windsurf"},
		macApps:      []string{"Windsurf.app"},
		macBin:       "Contents/Resources/app/bin/windsurf",
		winPaths:     []string{`%LOCALAPPDATA%\Programs\Windsurf\Windsurf.exe`},
		unixNames:    []string{"windsurf"},
		unixPaths:    []string{"/usr/share/windsurf/bin/windsurf"},
	},
	{
		ID: "kate", Name: "Kate",
		args: []string{"-l", "{line}", "{path}"},
		remote: func(host, path string, line int) []string {
			return []string{"-l", strconv.Itoa(line), "sftp://" + host + path}
		},
		macApps:   []string{"kate.app", "Kate.app"},
		macBin:    "Contents/MacOS/kate",
		winPaths:  []string{`%ProgramFiles%\Kate\bin\kate.exe`},
		unixNames: []string{"kate", "org.kde.kate"},
	},
}

// EditorByID returns the editor with id.
func EditorByID(id string) (Editor, bool) {
	for _, e := range Editors {
		if e.ID == id {
			return e, true
		}
	}
	return Editor{}, false
}

// Env is what detection reads of the machine; tests replace every field.
type Env struct {
	GOOS string
	Home string
	// Getenv reads an environment variable.
	Getenv func(string) string
	// Exists reports whether path is an existing regular file (or an app bundle's
	// program).
	Exists func(string) bool
	// Glob expands a pattern (filepath.Glob).
	Glob func(string) []string
	// LookPath finds a program on PATH.
	LookPath func(string) (string, error)
	// Spotlight returns app bundle paths for the bundle IDs (macOS; nil elsewhere).
	Spotlight func(bundleIDs []string) []string
}

// SystemEnv is this machine.
func SystemEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{
		GOOS:   runtime.GOOS,
		Home:   home,
		Getenv: os.Getenv,
		Exists: func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular()
		},
		Glob: func(p string) []string {
			m, _ := filepath.Glob(p)
			return m
		},
		LookPath:  exec.LookPath,
		Spotlight: spotlight,
	}
}

// spotlight asks Spotlight (one mdfind) for the apps with any of the bundle IDs.
func spotlight(bundleIDs []string) []string {
	if runtime.GOOS != "darwin" || len(bundleIDs) == 0 {
		return nil
	}
	var q []string
	for _, id := range bundleIDs {
		q = append(q, "kMDItemCFBundleIdentifier == '"+id+"'")
	}
	cmd := executil.Command("/usr/bin/mdfind", strings.Join(q, " || "))
	done := make(chan []byte, 1)
	go func() {
		out, _ := cmd.Output()
		done <- out
	}()
	select {
	case out := <-done:
		var apps []string
		for _, l := range strings.Split(string(out), "\n") {
			if l = strings.TrimSpace(l); strings.HasSuffix(l, ".app") {
				apps = append(apps, l)
			}
		}
		return apps
	case <-time.After(3 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return nil
	}
}

// unixDirs are looked in besides PATH: service managers start Syre with a minimal one.
var unixDirs = []string{"/usr/local/bin", "/usr/bin", "/bin", "/snap/bin", "/var/lib/flatpak/exports/bin", "~/.local/share/flatpak/exports/bin", "~/.local/bin", "~/bin", "/opt/homebrew/bin", "/home/linuxbrew/.linuxbrew/bin"}

// Detect returns the installed editors in preference order. macOS and Unix paths are
// joined with forward slashes, so tests can describe any OS from any OS.
func Detect(env Env) []Installed {
	var found []Installed
	var spot []string
	spotDone := false
	for _, e := range Editors {
		var prog string
		switch env.GOOS {
		case "darwin":
			if e.macBin == "" {
				continue
			}
			prog = findMac(env, e)
			if prog == "" && len(e.macBundleIDs) > 0 && env.Spotlight != nil {
				if !spotDone {
					var ids []string
					for _, x := range Editors {
						ids = append(ids, x.macBundleIDs...)
					}
					spot, spotDone = env.Spotlight(ids), true
				}
				for _, app := range spot {
					if p := path.Join(app, e.macBin); env.Exists(p) {
						prog = p
						break
					}
				}
			}
		case "windows":
			prog = findWindows(env, e)
		default:
			prog = findUnix(env, e)
		}
		if prog != "" {
			found = append(found, Installed{Editor: e, Program: prog})
		}
	}
	return found
}

func findMac(env Env, e Editor) string {
	for _, dir := range []string{"/Applications", path.Join(env.Home, "Applications"), "/Applications/Setapp"} {
		for _, app := range e.macApps {
			if p := path.Join(dir, app, e.macBin); env.Exists(p) {
				return p
			}
		}
	}
	return ""
}

func findWindows(env Env, e Editor) string {
	for _, pat := range e.winPaths {
		p := expandWindows(env, pat)
		if p == "" {
			continue
		}
		if strings.Contains(p, "*") {
			if env.Glob == nil {
				continue
			}
			m := env.Glob(p)
			slices.Sort(m)
			for i := len(m) - 1; i >= 0; i-- { // the newest version sorts last
				if env.Exists(m[i]) {
					return m[i]
				}
			}
			continue
		}
		if env.Exists(p) {
			return p
		}
	}
	return ""
}

// expandWindows expands %VAR% in pat; "" when a variable is unset (the path would be
// relative).
func expandWindows(env Env, pat string) string {
	var b strings.Builder
	for {
		i := strings.IndexByte(pat, '%')
		if i < 0 {
			b.WriteString(pat)
			return b.String()
		}
		j := strings.IndexByte(pat[i+1:], '%')
		if j < 0 {
			b.WriteString(pat)
			return b.String()
		}
		v := env.Getenv(pat[i+1 : i+1+j])
		if v == "" {
			return ""
		}
		b.WriteString(pat[:i])
		b.WriteString(v)
		pat = pat[i+2+j:]
	}
}

func findUnix(env Env, e Editor) string {
	home := func(p string) string {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			if env.Home == "" {
				return ""
			}
			return path.Join(env.Home, rest)
		}
		return p
	}
	for _, name := range e.unixNames {
		if env.LookPath != nil {
			if p, err := env.LookPath(name); err == nil && path.IsAbs(p) {
				return p
			}
		}
		for _, d := range unixDirs {
			if d = home(d); d == "" {
				continue
			}
			if p := path.Join(d, name); env.Exists(p) {
				return p
			}
		}
	}
	for _, p := range e.unixPaths {
		if p = home(p); p != "" && env.Exists(p) {
			return p
		}
	}
	return ""
}

var detectCache struct {
	sync.Mutex
	at   time.Time
	list []Installed
}

// DetectCached is Detect(SystemEnv()) reused for 30 seconds: Settings and every open
// ask, and macOS detection may run Spotlight.
func DetectCached() []Installed {
	detectCache.Lock()
	defer detectCache.Unlock()
	if detectCache.list == nil || time.Since(detectCache.at) > 30*time.Second {
		detectCache.list = Detect(SystemEnv())
		if detectCache.list == nil {
			detectCache.list = []Installed{}
		}
		detectCache.at = time.Now()
	}
	return detectCache.list
}

// RemotePath is path on a machine running remoteGOOS in the form editors put after an
// SSH host: forward slashes, a Windows drive as /C:/x.
func RemotePath(remoteGOOS, path string) string {
	if remoteGOOS != "windows" {
		return path
	}
	p := strings.ReplaceAll(path, `\`, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}
