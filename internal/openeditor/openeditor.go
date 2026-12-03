// Package openeditor opens a file in the user's own editor (SYR-KQNW8, SYR-5P4BG): a
// detected editor (VS Code, Cursor, ...), the OS default app, or the program of an
// optional editor.command, on this machine or, for editors that can, on an SSH host. It
// never runs a shell: the program is started directly with an argument list.
package openeditor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
)

// Command returns the program and arguments that open path (at line, 1 when <= 0) on
// goos. A non-empty command (e.g. "code -g {path}:{line}") replaces the OS default: it
// is split into arguments first and {path} and {line} are substituted inside each
// argument afterwards, so a path with spaces or quotes stays one argument. A command
// with no {path} gets the path as its last argument. path must be absolute, so it can
// never be read as an option.
func Command(goos, command, path string, line int) ([]string, error) {
	if !isAbs(goos, path) || strings.ContainsRune(path, 0) {
		return nil, errors.New("the file path is not absolute")
	}
	if line <= 0 {
		line = 1
	}
	if strings.TrimSpace(command) != "" {
		args, err := Split(command)
		if err != nil {
			return nil, fmt.Errorf("editor.command: %w", err)
		}
		if len(args) == 0 {
			return nil, errors.New("editor.command is empty")
		}
		if strings.Contains(args[0], "{") {
			return nil, errors.New("editor.command: the program name cannot be a placeholder")
		}
		hasPath := false
		for i, a := range args[1:] {
			if strings.Contains(a, "{path}") {
				hasPath = true
			}
			a = strings.ReplaceAll(a, "{path}", path)
			args[i+1] = strings.ReplaceAll(a, "{line}", strconv.Itoa(line))
		}
		if !hasPath {
			args = append(args, path)
		}
		return args, nil
	}
	switch goos {
	case "darwin":
		// -t: the default text editor, never the file's own app (open would launch a
		// .app, .command or .tool the agent wrote instead of opening it for editing).
		return []string{"open", "-t", path}, nil
	case "windows":
		return []string{"rundll32", "url.dll,FileProtocolHandler", path}, nil
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris":
		return []string{"xdg-open", path}, nil
	}
	return nil, fmt.Errorf("opening a file is not supported on %s", goos)
}

func isAbs(goos, path string) bool {
	if goos == "windows" {
		// A drive path (C:\x, C:/x) or a UNC path (\\host\share); a rooted path with no
		// drive (\x) is relative to the current drive.
		if len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
			c := path[0] | 0x20
			return c >= 'a' && c <= 'z'
		}
		return strings.HasPrefix(path, `\\`) && !strings.HasPrefix(path, `\\.\`) && !strings.HasPrefix(path, `\\?\`) && len(path) > 2
	}
	return strings.HasPrefix(path, "/")
}

// Split splits a command line into arguments with no shell semantics: spaces separate
// arguments, single or double quotes group text (and are dropped), and a backslash is
// an ordinary character (so Windows paths work). Nothing is expanded.
func Split(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	in := false // an argument is being built (an empty "" still counts)
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if in {
				args = append(args, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	if in {
		args = append(args, cur.String())
	}
	return args, nil
}

// Editor choices (editor.app): Automatic picks the first detected editor (then the OS
// default), an editor ID picks that editor (Automatic when it is not installed), System
// default is the OS's own app and Custom runs editor.command.
const (
	AppAuto   = "auto"
	AppSystem = "system"
	AppCustom = "custom"
)

// ErrNoRemote reports that the chosen editor cannot open a file over SSH.
var ErrNoRemote = errors.New("the editor cannot open files over SSH")

// Resolved is what an open starts: a detected editor, the OS default app or the custom
// command.
type Resolved struct {
	// Kind is "editor", AppSystem or AppCustom.
	Kind string
	// Editor is the editor started when Kind is "editor".
	Editor Installed
}

// Name is the editor's name for messages ("Visual Studio Code", "the system default app").
func (r Resolved) Name() string {
	switch r.Kind {
	case "editor":
		return r.Editor.Name
	case AppCustom:
		return "your editor command"
	}
	return "the system default app"
}

// Launcher starts programs; tests replace Detect and Start.
type Launcher struct {
	// GOOS is the operating system to launch for ("" = this one).
	GOOS string
	// App is the editor choice: "" or AppAuto, an editor ID, AppSystem or AppCustom.
	App string
	// Command is editor.command, used for AppCustom (and when App is "" and Command is
	// set, as $SYRE_EDITOR_COMMAND alone does).
	Command string
	// Detect lists the installed editors (nil = DetectCached).
	Detect func() []Installed
	// Start starts argv directly, without a shell (nil = start it and reap it in the background).
	Start func(argv []string) error
	// Home is the home folder extensions are looked for in (nil = os.UserHomeDir).
	Home string
}

func (l Launcher) goos() string {
	if l.GOOS != "" {
		return l.GOOS
	}
	return runtime.GOOS
}

// Resolve reports what Open would start.
func (l Launcher) Resolve() (Resolved, error) {
	app := strings.TrimSpace(l.App)
	cmd := strings.TrimSpace(l.Command)
	switch {
	case app == AppCustom || (app == "" && cmd != ""):
		if cmd == "" {
			return Resolved{}, errors.New("the custom editor command is empty")
		}
		return Resolved{Kind: AppCustom}, nil
	case app == AppSystem:
		return Resolved{Kind: AppSystem}, nil
	}
	detect := l.Detect
	if detect == nil {
		detect = DetectCached
	}
	list := detect()
	if app != "" && app != AppAuto {
		for _, e := range list {
			if e.ID == app {
				return Resolved{Kind: "editor", Editor: e}, nil
			}
		}
		// Not installed (any more): fall through to Automatic.
	}
	if len(list) > 0 {
		return Resolved{Kind: "editor", Editor: list[0]}, nil
	}
	return Resolved{Kind: AppSystem}, nil
}

// Open opens path (at line) in the editor and reports what it started.
func (l Launcher) Open(path string, line int) (Resolved, error) {
	goos := l.goos()
	r, err := l.Resolve()
	if err != nil {
		return r, err
	}
	var argv []string
	switch r.Kind {
	case "editor":
		argv, err = editorArgv(goos, r.Editor, path, line)
	case AppCustom:
		argv, err = Command(goos, l.Command, path, line)
	default:
		argv, err = Command(goos, "", path, line)
		if err == nil && goos != "darwin" {
			// The OS opener runs what it is given if the file is a program: refuse those, so
			// "Open in editor" on a file an agent wrote can never start it.
			var mode os.FileMode
			if goos == runtime.GOOS {
				if fi, err := os.Stat(path); err == nil {
					mode = fi.Mode()
				}
			}
			if Runnable(goos, path, mode) {
				return r, errors.New("this file would run instead of opening; choose an editor in Settings to open it")
			}
		}
	}
	if err != nil {
		return r, err
	}
	return r, l.start(argv)
}

// OpenRemote opens path (in remoteGOOS's form) on the SSH host in the chosen editor, or
// returns ErrNoRemote when that editor cannot (the caller then opens a copy).
func (l Launcher) OpenRemote(host, remoteGOOS, path string, line int) (Resolved, error) {
	r, err := l.Resolve()
	if err != nil {
		return r, err
	}
	home := l.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if r.Kind != "editor" || !r.Editor.CanRemote(home) {
		return r, ErrNoRemote
	}
	if !validRemoteHost(host) {
		return r, fmt.Errorf("invalid SSH host %q", host)
	}
	if line <= 0 {
		line = 1
	}
	rp := RemotePath(remoteGOOS, path)
	if !strings.HasPrefix(rp, "/") || strings.ContainsRune(rp, 0) {
		return r, errors.New("the file path is not absolute")
	}
	argv := append([]string{r.Editor.Program}, r.Editor.remote(host, rp, line)...)
	return r, l.start(argv)
}

// validRemoteHost accepts an ssh destination ([user@]host, an ssh_config alias) that
// can never be read as an option or break out of a URL.
func validRemoteHost(h string) bool {
	if h == "" || len(h) > 255 || strings.HasPrefix(h, "-") {
		return false
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("._-@:[]", r):
		default:
			return false
		}
	}
	return true
}

func editorArgv(goos string, e Installed, path string, line int) ([]string, error) {
	if !isAbs(goos, path) || strings.ContainsRune(path, 0) {
		return nil, errors.New("the file path is not absolute")
	}
	if line <= 0 {
		line = 1
	}
	argv := []string{e.Program}
	for _, a := range e.args {
		a = strings.ReplaceAll(a, "{path}", path)
		argv = append(argv, strings.ReplaceAll(a, "{line}", strconv.Itoa(line)))
	}
	return argv, nil
}

func (l Launcher) start(argv []string) error {
	start := l.Start
	if start == nil {
		start = startProcess
	}
	return start(argv)
}

func startProcess(argv []string) error {
	cmd := executil.CommandNoConsole(argv[0], argv[1:]...)
	detach(cmd)
	if runtime.GOOS != "windows" && os.Getenv("PATH") == "" {
		// Editor CLIs are often scripts (#!/usr/bin/env bash); a service may run with no PATH.
		cmd.Env = append(os.Environ(), "PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start %s: %w", filepath.Base(argv[0]), err)
	}
	go func() { _ = cmd.Wait() }() // reap it; an editor started in the foreground may run for hours
	return nil
}

// runnableExt lists the extensions the Windows and Linux openers run rather than open.
var runnableExt = map[string]bool{
	".exe": true, ".com": true, ".bat": true, ".cmd": true, ".ps1": true, ".psm1": true,
	".vbs": true, ".vbe": true, ".js": true, ".jse": true, ".wsf": true, ".wsh": true,
	".msi": true, ".msp": true, ".msc": true, ".scr": true, ".pif": true, ".lnk": true,
	".url": true, ".hta": true, ".cpl": true, ".jar": true, ".reg": true, ".inf": true,
	".scf": true, ".application": true, ".appref-ms": true, ".appx": true, ".msix": true,
	".gadget": true, ".desktop": true, ".appimage": true, ".run": true, ".deb": true, ".rpm": true,
}

// Runnable reports whether the OS default opener on goos would run path rather than
// open it: a program or script by extension, or (outside Windows) an executable file.
func Runnable(goos, path string, mode os.FileMode) bool {
	name := path[strings.LastIndexAny(path, `/\`)+1:] // either separator: path may be from another OS
	ext := ""
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		ext = strings.ToLower(name[i:])
	}
	if runnableExt[ext] {
		return true
	}
	return goos != "windows" && mode.IsRegular() && mode&0o111 != 0
}
