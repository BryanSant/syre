//go:build !unix && !windows

package executil

import (
	"os/exec"
	"sync"
)

// probeTree on platforms without process groups or jobs: only the child is killed.
type probeTree struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

func (t *probeTree) prepare(*exec.Cmd) {}

func (t *probeTree) started(cmd *exec.Cmd) error {
	t.mu.Lock()
	t.cmd = cmd
	t.mu.Unlock()
	return nil
}

func (t *probeTree) kill() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
}

func (t *probeTree) release() {}
