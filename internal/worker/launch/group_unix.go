//go:build !windows

package launch

import (
	"errors"
	"os/exec"
	"syscall"
)

// SetGroup makes the child lead a new process group so the whole tree can be signalled.
func SetGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// KillGroup signals the child's process group: SIGTERM, or SIGKILL when hard.
func KillGroup(cmd *exec.Cmd, hard bool) {
	if cmd.Process == nil {
		return
	}
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGKILL
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, sig); err != nil && !hard {
		_ = cmd.Process.Signal(sig)
	}
}

// Tree is a child's process tree, to wait for once it is killed: its process group.
type Tree struct{ pgid int }

// TreeOf is cmd's process tree (SetGroup made it lead its own group).
func TreeOf(cmd *exec.Cmd) Tree {
	if cmd.Process == nil {
		return Tree{}
	}
	return Tree{pgid: cmd.Process.Pid}
}

// running reports whether a process of the tree has not exited.
func (t Tree) running() bool {
	return t.pgid > 0 && !errors.Is(syscall.Kill(-t.pgid, 0), syscall.ESRCH)
}

// Kill hard-kills what is left of the tree.
func (t Tree) Kill() {
	if t.pgid > 0 {
		_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
	}
}
