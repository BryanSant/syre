package executil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Probes: short, read-only commands that ask the host something (`git --version`,
// `gh auth status`, `nvidia-smi`, `podman info`). A context deadline alone does not
// bound them: on expiry os/exec kills only the direct child, then Output/CombinedOutput
// keep reading stdout/stderr until every descendant holding the pipes exits (a .cmd
// shim's node, the Microsoft Store python alias's real python, gcloud's python), and a
// child that cannot be killed keeps Wait blocked. Probe runs the command in its own
// process tree (a Job Object on Windows, a process group elsewhere), kills the whole tree
// at the deadline, abandons the pipes WaitDelay later, and returns no later than
// timeout + ProbeWaitDelay + probeGrace whatever the child and its descendants do.

const (
	// ProbeWaitDelay is how long a probe's pipes are drained after its tree was killed
	// (or after the child exited while a descendant still held them).
	ProbeWaitDelay = 250 * time.Millisecond
	// probeGrace is the last margin after ProbeWaitDelay: when even that passes (the
	// child could not be reaped), the probe returns and leaves the waiter behind.
	probeGrace = 250 * time.Millisecond
	// probeOutputCap bounds the output a probe keeps.
	probeOutputCap = 1 << 20
)

// ProbeTimeoutError reports a probe that did not finish within its deadline; its process
// tree was killed. The answer it would have given is unknown.
type ProbeTimeoutError struct {
	Name  string        // the command (base name)
	After time.Duration // how long it ran before it was given up
}

func (e *ProbeTimeoutError) Error() string {
	return fmt.Sprintf("probe %s timed out after %s", e.Name, e.After.Round(time.Millisecond))
}

// Is makes errors.Is(err, context.DeadlineExceeded) hold for a timed-out probe.
func (e *ProbeTimeoutError) Is(target error) bool { return target == context.DeadlineExceeded }

// Probe runs name with args under a hard deadline (timeout, or ctx's deadline when that
// is sooner) and returns its stdout. See the package notes above: the call returns within
// the deadline plus about half a second, the command's whole process tree is killed when
// it times out, and a timeout is logged (see SetProbeLogger) and returned as a
// *ProbeTimeoutError.
func Probe(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	return ProbeWith(ctx, timeout, ProbeOptions{}, name, args...)
}

// ProbeCombined is Probe returning stdout and stderr interleaved, like CombinedOutput.
func ProbeCombined(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	return ProbeWith(ctx, timeout, ProbeOptions{Combined: true}, name, args...)
}

// ProbeOptions adjusts a probe.
type ProbeOptions struct {
	Combined bool     // return stderr interleaved with stdout
	Env      []string // the child's environment (nil: this process's)
}

// ProbeWith is Probe with options.
func ProbeWith(parent context.Context, timeout time.Duration, opts ProbeOptions, name string, args ...string) ([]byte, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tree := &probeTree{}
	cmd := CommandContext(ctx, name, args...)
	cmd.Env = opts.Env
	var stdout probeBuffer
	cmd.Stdout = &stdout
	if opts.Combined {
		cmd.Stderr = &stdout // the same writer: os/exec shares one pipe
	}
	tree.prepare(cmd)
	cmd.Cancel = func() error {
		tree.kill()
		return nil
	}
	cmd.WaitDelay = ProbeWaitDelay
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := tree.started(cmd); err != nil {
		tree.kill()
		go cmd.Wait() //nolint:errcheck // reaps the killed child
		tree.release()
		return nil, err
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		// cmd.Cancel kills the tree; Wait gives up on the pipes after WaitDelay. A child
		// that cannot be reaped does not hold the caller past the grace.
		hard := time.NewTimer(ProbeWaitDelay + probeGrace)
		select {
		case err = <-done:
		case <-hard.C:
			tree.kill()
			err = ctx.Err()
		}
		hard.Stop()
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The child exited but a descendant kept the pipes open: it goes too.
		tree.kill()
	}
	tree.release()

	out := stdout.bytes()
	switch {
	case err == nil:
		noteProbeOK(probeName(name))
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		terr := &ProbeTimeoutError{Name: probeName(name), After: time.Since(start)}
		noteProbeTimeout(terr)
		return out, terr
	case ctx.Err() != nil:
		return out, ctx.Err()
	}
	return out, err
}

func probeName(name string) string {
	base := filepath.Base(name)
	if ext := filepath.Ext(base); strings.EqualFold(ext, ".exe") || strings.EqualFold(ext, ".cmd") || strings.EqualFold(ext, ".bat") {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// probeBuffer is a bounded, goroutine-safe output buffer: an abandoned probe's copy
// goroutines may still write into it after the probe returned.
type probeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *probeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := probeOutputCap - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *probeBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// Probe timeouts are logged at warning level once per episode: the first timeout of a
// command, and again only after it succeeded in between.
var (
	probeLogger   atomic.Pointer[slog.Logger]
	probeTimedOut sync.Map // name -> struct{}
)

// SetProbeLogger sets where probe timeouts are logged (default: slog.Default()).
func SetProbeLogger(l *slog.Logger) { probeLogger.Store(l) }

func noteProbeTimeout(e *ProbeTimeoutError) {
	l := probeLogger.Load()
	if l == nil {
		l = slog.Default()
	}
	if _, seen := probeTimedOut.LoadOrStore(e.Name, struct{}{}); seen {
		l.Debug("probe timed out again; reported as unavailable", "tool", e.Name, "after", e.After.Round(time.Millisecond))
		return
	}
	l.Warn("probe timed out; its process tree was killed and it is reported as unavailable",
		"tool", e.Name, "after", e.After.Round(time.Millisecond))
}

func noteProbeOK(name string) { probeTimedOut.Delete(name) }
