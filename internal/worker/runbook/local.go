package runbook

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/runbook/spec"
	"github.com/BryanSant/syre/internal/worker/launch"
)

// outputMax caps what a command's output keeps (its end) before the report's tail.
const outputMax = 64 << 10

// Local runs a runbook on this machine: scripts in a private directory of their own,
// privileged commands through `sudo -n` (never a password: when sudo would ask for one,
// privileged steps cannot run here and the run fails before any step, saying how to
// allow it).
type Local struct {
	// Dir is the directory the scripts are written to (0700, its scripts 0700). The
	// caller makes it and removes it.
	Dir string
	// Sudo is the sudo binary ("sudo").
	Sudo string
	// OSRelease is the os-release file ("/etc/os-release").
	OSRelease string
	// Tofu is the OpenTofu binary a tofu step runs ("tofu", found on PATH).
	Tofu string
}

var _ Runner = (*Local)(nil)

func (l *Local) sudo() string {
	if l.Sudo != "" {
		return l.Sudo
	}
	return "sudo"
}

// Host reads this machine's GOOS, GOARCH and os-release.
func (l *Local) Host(context.Context) (spec.Host, error) {
	h := spec.Host{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if runtime.GOOS != "linux" {
		return h, nil
	}
	path := l.OSRelease
	if path == "" {
		path = "/etc/os-release"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return h, err
	}
	h.Distro, h.Like, h.Version = ParseOSRelease(raw)
	return h, nil
}

// ParseOSRelease reads ID, ID_LIKE and VERSION_ID from an os-release file.
func ParseOSRelease(raw []byte) (id string, like []string, version string) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			id = strings.ToLower(v)
		case "ID_LIKE":
			like = strings.Fields(strings.ToLower(v))
		case "VERSION_ID":
			version = v
		}
	}
	return id, like, version
}

// currentUser is syred's user name ("" when it cannot be read).
func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// Elevate checks sudo runs without a password.
func (l *Local) Elevate(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := executil.CommandContext(cctx, l.sudo(), "-n", "true").CombinedOutput()
	if err == nil {
		return nil
	}
	who := "this user"
	if u, uerr := user.Current(); uerr == nil && u.Username != "" {
		who = u.Username
	}
	host, _ := os.Hostname() // only for the message
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		detail = err.Error()
	}
	return fmt.Errorf("privileged steps need passwordless sudo for %s on %s, and sudo -n refused (%s). syred never stores or asks for a password. "+
		"Allow it once on the machine, e.g. `echo '%s ALL=(ALL) NOPASSWD: ALL' | sudo tee /etc/sudoers.d/syre-%s && sudo chmod 0440 /etc/sudoers.d/syre-%s` "+
		"(or a narrower rule naming the commands the scripts run), then apply the runbook again", who, host, detail, who, who, who)
}

// Prepare writes the scripts under Dir, each at its repo path.
func (l *Local) Prepare(_ context.Context, scripts []protocol.RunbookScript) error {
	if l.Dir == "" {
		return errors.New("no script directory")
	}
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(l.Dir, 0o700); err != nil {
		return err
	}
	for _, s := range scripts {
		dst := filepath.Join(l.Dir, filepath.FromSlash(s.Path))
		if rel, err := filepath.Rel(l.Dir, dst); err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("script %s leaves the script directory", s.Path)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(s.Content), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Run runs c with /bin/sh in Dir, as root through sudo -n when privileged. A timeout
// signals the command's process group (sudo passes the signal on to what it runs).
func (l *Local) Run(ctx context.Context, c Cmd) Output {
	argv := []string{"/bin/sh"}
	dir := l.Dir
	switch {
	case c.Script != "":
		argv = append(argv, filepath.Join(l.Dir, filepath.FromSlash(c.Script)))
	case len(c.Exec) > 0:
		argv, dir = slices.Clone(c.Exec), filepath.Join(l.Dir, filepath.FromSlash(c.Dir))
		if argv[0] == Tofu && l.Tofu != "" {
			argv[0] = l.Tofu
		}
	default:
		argv = append(argv, "-c", c.Shell)
	}
	env := append([]string{EnvDir + "=" + l.Dir, EnvUser + "=" + currentUser()}, c.Env...)
	if c.Privileged {
		// sudo resets the environment: the runbook's variables go through env.
		argv = append(append([]string{l.sudo(), "-n", "--", "/usr/bin/env"}, env...), argv...)
	}
	rctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	cmd := executil.CommandContext(rctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	launch.SetGroup(cmd)
	cmd.Cancel = func() error {
		launch.KillGroup(cmd, false)
		return nil
	}
	cmd.WaitDelay = 10 * time.Second
	buf := launch.NewTailBuffer(outputMax)
	cmd.Stdout, cmd.Stderr = buf, buf
	err := cmd.Run()
	out := Output{Output: []byte(buf.String())}
	var exit *exec.ExitError
	switch {
	case rctx.Err() != nil && ctx.Err() == nil:
		out.Exit, out.TimedOut = -1, true
	case ctx.Err() != nil:
		out.Exit, out.Err = -1, context.Cause(ctx)
	case err == nil:
	case errors.As(err, &exit):
		out.Exit = exit.ExitCode()
	default:
		out.Exit, out.Err = -1, err
	}
	return out
}
