// Package launch starts the processes syred manages: agent engines and pipeline steps.
// A launch with a Spec is a managed session for the machine's guardrails
// (internal/worker/guard): contained, deprioritised and sheddable under memory pressure,
// and run in a container when the project names an image (hermetic_container). Every
// managed process leads its own process group so the whole tree can be stopped.
package launch

import (
	"context"
	"os/exec"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/guard"
)

// Spec marks a launch as a managed session. Probes and quick commands launch without one.
type Spec struct {
	// Owner is the chat id ("verify:<chat id>" for an issue gate's steps).
	Owner    string
	Kind     protocol.ShedSession
	Priority guard.Priority
	Headless bool
	// Agent and Container: the session's project names a container image
	// (hermetic_container, SYR-4HJ5Q), or the machine's guardrail mode does.
	Agent     string
	Container *protocol.ContainerSpec
}

// Command builds the command for binary/args, prepared by the guard when spec is set (on
// Linux that may wrap it in a systemd scope). When an image applies (hermetic_container)
// the command runs in a container: dir is mounted and env (what Syre sets) passed in.
// Call Attach after Start.
func Command(spec *Spec, binary string, args []string, dir string, env []string) (*exec.Cmd, *guard.Launch, error) {
	if spec == nil {
		return executil.Command(binary, args...), nil, nil
	}
	ls := guard.LaunchSpec{
		Binary: binary, Args: args, Owner: spec.Owner, Kind: spec.Kind, Priority: spec.Priority, Headless: spec.Headless,
	}
	cl, err := container.Default().Prepare(context.Background(), container.Request{
		Spec: spec.Container, Agent: spec.Agent, Owner: spec.Owner, Kind: spec.Kind,
		Binary: binary, Args: args, Dir: dir, Env: env,
	})
	if err != nil {
		return nil, nil, err
	}
	if cl != nil {
		ls.Binary, ls.Args, ls.Container = cl.Binary, cl.Args, cl.Ref
	}
	l := guard.Default().Prepare(ls)
	return executil.Command(l.Binary, l.Args...), l, nil
}

// Attach hands a started command to the guard (nil when the launch had no Spec).
func Attach(l *guard.Launch, cmd *exec.Cmd) *guard.Session {
	if l == nil || cmd.Process == nil {
		return nil
	}
	return l.Attach(cmd.Process.Pid)
}

// TailBuffer is an io.Writer keeping the last N bytes written. Safe for concurrent use.
type TailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

// NewTailBuffer keeps the last max bytes.
func NewTailBuffer(max int) *TailBuffer { return &TailBuffer{max: max} }

func (t *TailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(b), nil
}

func (t *TailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Wait waits until every process of the tree has exited (and so closed the files it
// held, which Windows will not delete while open), at most timeout; false when one still
// runs.
func (t Tree) Wait(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for t.running() {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}
