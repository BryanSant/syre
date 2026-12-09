package deploy

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/textutil"
)

// Runner runs the service manager's commands (systemctl, loginctl, journalctl). Tests
// replace it with a fake that records the calls.
type Runner interface {
	// Run runs name with args and returns its standard output. A command that exits
	// non-zero returns its output and an error carrying its standard error.
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// execRunner runs the commands on this machine.
type execRunner struct{ env []string }

// NewRunner runs the commands on this machine (the applier's, and the checks'
// systemctl and journalctl). The user manager is reached through $XDG_RUNTIME_DIR: a
// syred started outside a login session (over SSH, by a system service) may not have
// it, so it is set to the user's runtime directory when that exists.
func NewRunner() Runner {
	if os.Getenv("XDG_RUNTIME_DIR") != "" {
		return execRunner{}
	}
	dir := fmt.Sprintf("/run/user/%d", os.Getuid())
	if _, err := os.Stat(dir); err != nil {
		return execRunner{}
	}
	return execRunner{env: append(os.Environ(), "XDG_RUNTIME_DIR="+dir)}
}

func (r execRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := executil.CommandContext(ctx, name, args...)
	cmd.Env = r.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		msg = textutil.EllipsizeBytes(msg, 400)

		return stdout.Bytes(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
	}
	return stdout.Bytes(), nil
}
