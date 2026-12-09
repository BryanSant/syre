package guest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/textutil"
)

// Helpers the disposable guests' backends share.

// disposablePrefix starts the name of every disposable guest (a container, a WSL
// distribution), so none ever collides with a guest a person made.
const disposablePrefix = "syre-proof-"

// outputMax bounds what Exec keeps of a command's output (its end).
const outputMax = 256 << 10

// readyTimeout bounds waiting for a booted guest's init.
const readyTimeout = 90 * time.Second

// randomName is a fresh disposable guest name.
func randomName() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; a clock suffix is unique enough.
		return fmt.Sprintf("%s%08x", disposablePrefix, uint32(time.Now().UnixNano()))
	}
	return disposablePrefix + hex.EncodeToString(b[:])
}

// preparedKey names a prepared base (the base image with setupScript run in it) for arch.
func preparedKey(ref, arch string) string {
	sum := sha256.Sum256([]byte(ref + "\n" + setupScript + arch))
	return hex.EncodeToString(sum[:])[:12]
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// runCmd runs bin with args and stdin to its end, keeping the end of its combined
// output. env (nil: inherited) replaces the environment.
func runCmd(ctx context.Context, bin string, args []string, env []string, stdin []byte) ExecResult {
	cmd := executil.CommandContext(ctx, bin, args...)
	if env != nil {
		cmd.Env = env
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out := &tailWriter{max: outputMax}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	res := ExecResult{Output: out.buf}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		res.Exit, res.Err = -1, context.Cause(ctx)
	case err == nil:
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		res.Exit = exit.ExitCode()
	default:
		res.Exit, res.Err = -1, err
	}
	return res
}

// failure describes a command that did not exit 0, for an error.
func failure(what string, r ExecResult) error {
	msg := strings.TrimSpace(string(r.Output))
	if len(msg) > 2000 {
		msg = "…" + textutil.TailBytes(msg, 2000)

	}
	switch {
	case r.Err != nil && msg != "":
		return fmt.Errorf("%s: %w: %s", what, r.Err, msg)
	case r.Err != nil:
		return fmt.Errorf("%s: %w", what, r.Err)
	case msg != "":
		return fmt.Errorf("%s: exit %d: %s", what, r.Exit, msg)
	}
	return fmt.Errorf("%s: exit %d", what, r.Exit)
}

// waitSystemd waits until the guest's systemd says it is running (or degraded: a unit
// failed, which a fresh server may have too).
func waitSystemd(ctx context.Context, d Disposable) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	var last string
	for {
		r := d.Exec(ctx, ExecRequest{Argv: []string{"systemctl", "is-system-running"}})
		last = strings.TrimSpace(string(r.Output))
		if strings.HasPrefix(last, "running") || strings.HasPrefix(last, "degraded") {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest's systemd did not finish starting within %s (last: %q)", readyTimeout, last)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// cleanupContext is a context to destroy a guest with even when ctx has ended.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}
