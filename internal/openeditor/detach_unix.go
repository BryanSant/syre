//go:build !windows

package openeditor

import (
	"os/exec"
	"syscall"
)

// detach starts the editor in its own session, so a signal to the hub's process group
// (Ctrl+C, a service stop) does not close the user's editor.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
