//go:build !windows

package worker

import (
	"os/exec"
	"syscall"
)

// startExecHost starts the command build returns in its own session: it is no part of
// syred's process group or terminal, and outlives syred.
func startExecHost(build func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := build()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, cmd.Start()
}

// reapExecHost collects the exit status of an ended host that is this process's child,
// so it does not stay a zombie: one this syred started, or, in a syred that restarted in
// place (exec, the same pid), one its previous self started. Any other pid is left alone.
func reapExecHost(pid int) {
	if pid > 0 {
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	}
}
