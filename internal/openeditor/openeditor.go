// Package openeditor opens a file on this machine in the user's own editor (SYR-KQNW8):
// the OS default app, or the program of an optional editor.command. It never runs a
// shell: the program is started directly with an argument list.
package openeditor

import (
	"errors"
	"fmt"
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
		return []string{"open", path}, nil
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
