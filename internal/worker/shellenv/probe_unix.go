//go:build !windows

package shellenv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
)

func defaultProbe(ctx context.Context) (map[string]string, string, error) {
	sh := resolveLoginShell()
	if sh == "" {
		return nil, "fallback", errors.New("shellenv: could not determine user login shell")
	}

	base := filepath.Base(sh)
	supportsInteractive := base == "zsh" || base == "bash" || base == "fish" || base == "ksh" || base == "mksh"

	if supportsInteractive {
		env, err := runShellProbe(ctx, sh, []string{"-l", "-i", "-c", probeScript(base)})
		if err == nil {
			return env, fmt.Sprintf("shell (%s -l -i)", sh), nil
		}
		// If interactive login shell failed or timed out (e.g. rc file started
		// tmux or blocked on a prompt), fall back to a non-interactive login
		// shell with a fresh short timeout.
		fctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if fenv, ferr := runShellProbe(fctx, sh, []string{"-l", "-c", probeScript(base)}); ferr == nil {
			return fenv, fmt.Sprintf("shell (%s -l)", sh), nil
		}
		return nil, fmt.Sprintf("fallback (%s)", sh), err
	}

	env, err := runShellProbe(ctx, sh, []string{"-l", "-c", probeScript(base)})
	if err != nil {
		return nil, fmt.Sprintf("fallback (%s)", sh), err
	}
	return env, fmt.Sprintf("shell (%s -l)", sh), nil
}

func probeScript(shellBase string) string {
	// Prefer NUL-delimited `env -0` (handles multiline values); fall back to
	// plain `env` for BSD/older macOS where `/usr/bin/env` lacks `-0`.
	if shellBase == "fish" {
		return "printf '" + startMarker + "'; env -0 2>/dev/null; or env; printf '" + endMarker + "'"
	}
	return "printf '" + startMarker + "'; env -0 2>/dev/null || env; printf '" + endMarker + "'"
}

func runShellProbe(ctx context.Context, sh string, args []string) (map[string]string, error) {
	// A bounded probe: an rc file that blocks, or starts something that keeps stdout
	// open (tmux, an agent), cannot hold the caller past the deadline; the shell's whole
	// process group is killed then.
	timeout := DefaultTimeout
	if dl, ok := ctx.Deadline(); ok {
		timeout = time.Until(dl)
	}
	out, waitErr := executil.ProbeWith(ctx, timeout, executil.ProbeOptions{Env: append(os.Environ(), ProbeEnvVar+"=1")}, sh, args...)
	if waitErr != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("shellenv: %s %s timed out: %w", sh, strings.Join(args, " "), ctx.Err())
	}

	// Even if a user's rc file exited non-zero after printing the markers,
	// accept valid sentinel output; otherwise report the exit error.
	env, parseErr := ParseSentinelEnv(out, startMarker, endMarker)
	if parseErr == nil {
		return env, nil
	}
	if waitErr != nil {
		return nil, fmt.Errorf("shellenv: %s failed: %w", sh, waitErr)
	}
	return nil, parseErr
}

// resolveLoginShell returns the user's configured login shell, preferring the
// OS user database over $SHELL because launchd/systemd may omit or override
// $SHELL.
func resolveLoginShell() string {
	if sh := lookupUserShell(); isExecutable(sh) {
		return sh
	}
	if sh := strings.TrimSpace(os.Getenv("SHELL")); isExecutable(sh) {
		return sh
	}
	candidates := []string{"/bin/bash", "/bin/zsh", "/bin/sh"}
	if runtime.GOOS == "darwin" {
		candidates = []string{"/bin/zsh", "/bin/bash", "/bin/sh"}
	}
	for _, c := range candidates {
		if isExecutable(c) {
			return c
		}
	}
	return ""
}

func lookupUserShell() string {
	if runtime.GOOS == "darwin" {
		if u, err := user.Current(); err == nil && u.Username != "" {
			if out, err := executil.Probe(context.Background(), time.Second, "dscl", ".", "-read", "/Users/"+u.Username, "UserShell"); err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "UserShell:"); ok {
						if sh := strings.TrimSpace(rest); sh != "" {
							return sh
						}
					}
				}
			}
		}
		return ""
	}
	return shellFromPasswd("/etc/passwd", os.Getuid())
}

func shellFromPasswd(path string, uid int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	want := strconv.Itoa(uid)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) >= 7 && parts[2] == want {
			return strings.TrimSpace(parts[6])
		}
	}
	return ""
}

func isExecutable(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func defaultRCStamp() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	files := []string{
		filepath.Join(home, ".zshenv"),
		filepath.Join(home, ".zprofile"),
		filepath.Join(home, ".zshrc"),
		filepath.Join(home, ".bash_profile"),
		filepath.Join(home, ".bashrc"),
		filepath.Join(home, ".profile"),
		filepath.Join(home, ".config", "fish", "config.fish"),
	}
	var b strings.Builder
	for _, p := range files {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		b.WriteString(p)
		b.WriteByte('=')
		b.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(info.Size(), 10))
		b.WriteByte(';')
	}
	return b.String()
}
