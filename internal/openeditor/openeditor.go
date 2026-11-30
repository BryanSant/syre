// Package openeditor opens a file on this machine in the user's own editor (SYR-KQNW8):
// the OS default app, or the program of an optional editor.command. It never runs a
// shell: the program is started directly with an argument list.
package openeditor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

// Launcher starts programs; tests replace Start.
type Launcher struct {
	// GOOS is the operating system to launch for ("" = this one).
	GOOS string
	// Command is the optional editor.command.
	Command string
	// Start starts argv directly, without a shell (nil = start it and reap it in the background).
	Start func(argv []string) error
}

// Open opens path (at line) in the editor.
func (l Launcher) Open(path string, line int) error {
	goos := l.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	argv, err := Command(goos, l.Command, path, line)
	if err != nil {
		return err
	}
	if strings.TrimSpace(l.Command) == "" && goos != "darwin" {
		// The OS opener runs what it is given if the file is a program: refuse those, so
		// "Open in editor" on a file an agent wrote can never start it.
		var mode os.FileMode
		if goos == runtime.GOOS {
			if fi, err := os.Stat(path); err == nil {
				mode = fi.Mode()
			}
		}
		if Runnable(goos, path, mode) {
			return errors.New("this file would run instead of opening; set editor.command to open it in your editor")
		}
	}
	start := l.Start
	if start == nil {
		start = startProcess
	}
	return start(argv)
}

func startProcess(argv []string) error {
	cmd := exec.Command(argv[0], argv[1:]...)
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
