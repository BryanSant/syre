package login

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/scratch"
)

// browserShim is a temporary executable placed in BROWSER so agent CLIs that try to
// launch a browser hand their sign-in URL back to the login engine without opening
// a browser window or writing to logs.
type browserShim struct {
	dir        string
	scriptPath string
	urlFile    string
}

func newBrowserShim() (*browserShim, error) {
	dir, err := scratch.MkdirTemp("syre-login-*")
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0o700)
	}
	urlFile := filepath.Join(dir, "url")
	if err := os.WriteFile(urlFile, nil, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	var scriptPath, content string
	if runtime.GOOS == "windows" {
		scriptPath = filepath.Join(dir, "browser.cmd")
		// %1 keeps the caller's quotes, so a URL's & and ^ stay inside them instead of
		// ending the command; the redirect comes first so a trailing digit is never read
		// as a file handle. Watch strips the quotes.
		content = fmt.Sprintf("@echo off\r\n>>\"%s\" echo %%1\r\n", urlFile)
	} else {
		scriptPath = filepath.Join(dir, "browser.sh")
		escaped := strings.ReplaceAll(urlFile, "'", "'\\''")
		content = fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$1\" >> '%s'\n", escaped)
	}
	if err := os.WriteFile(scriptPath, []byte(content), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &browserShim{
		dir:        dir,
		scriptPath: scriptPath,
		urlFile:    urlFile,
	}, nil
}

// Path returns the executable path to set as BROWSER.
func (s *browserShim) Path() string {
	if s == nil {
		return ""
	}
	return s.scriptPath
}

// Watch polls the shim's URL file until ctx ends and sends each newly captured URL
// to ch (never logging the URL). A poll stats the file and reads only the complete
// lines appended since the last one.
func (s *browserShim) Watch(ctx context.Context, ch chan<- string) {
	if s == nil {
		return
	}
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	var off int64 // bytes of complete lines handled
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fresh, err := readFrom(s.urlFile, off)
			end := bytes.LastIndexByte(fresh, '\n')
			if err != nil || end < 0 {
				continue
			}
			off += int64(end + 1)
			for line := range strings.SplitSeq(string(fresh[:end]), "\n") {
				u := strings.Trim(strings.TrimSpace(line), `"`)
				if u == "" {
					continue
				}
				select {
				case ch <- u:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// readFrom returns what path holds past off (nothing when it has not grown).
func readFrom(path string, off int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= off {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	buf := make([]byte, fi.Size()-off)
	n, err := f.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// Close removes the temporary shim directory and captured URL file.
func (s *browserShim) Close() {
	if s == nil || s.dir == "" {
		return
	}
	_ = os.RemoveAll(s.dir)
}

// buildLoginEnv builds the PTY environment for a login session: the account's profile
// env plus TERM=xterm-256color, BROWSER=<shim>, and SSH_CONNECTION/SSH_TTY so CLIs
// choose device-code or paste-code flows rather than attempting local browser callbacks.
func buildLoginEnv(base []string, browserPath string) []string {
	overrides := map[string]string{
		"TERM":           "xterm-256color",
		"SSH_CONNECTION": "127.0.0.1 54321 127.0.0.1 22",
		"SSH_TTY":        "/dev/pts/0",
	}
	if browserPath != "" {
		overrides["BROWSER"] = browserPath
	}
	fold := runtime.GOOS == "windows"
	norm := func(k string) string {
		if fold {
			return strings.ToUpper(k)
		}
		return k
	}
	skip := make(map[string]bool, len(overrides))
	for k := range overrides {
		skip[norm(k)] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if !skip[norm(k)] {
			out = append(out, kv)
		}
	}
	for _, k := range []string{"TERM", "SSH_CONNECTION", "SSH_TTY", "BROWSER"} {
		if v, ok := overrides[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}
