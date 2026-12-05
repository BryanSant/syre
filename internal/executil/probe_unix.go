//go:build unix

package executil

import (
	"os/exec"
	"sync"
	"syscall"
)

// probeTree holds a probe's processes on Unix: the child leads a new process group, and
// kill signals the whole group (descendants that start their own session or group have
// detached on purpose and are not followed).
type probeTree struct {
	mu   sync.Mutex
	pgid int
}

func (t *probeTree) prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
}

func (t *probeTree) started(cmd *exec.Cmd) error {
	t.mu.Lock()
	t.pgid = cmd.Process.Pid
	t.mu.Unlock()
	return nil
}

// kill sends SIGKILL to the probe's process group: the child and every descendant still
// in it. The group id stays reserved while any member lives, so it is never a stranger's.
func (t *probeTree) kill() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pgid > 0 {
		_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
	}
}

func (t *probeTree) release() {}
