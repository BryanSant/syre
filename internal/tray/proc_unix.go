//go:build !windows

package tray

import (
	"os/exec"
	"syscall"
)

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func hideWindow(*exec.Cmd) {}

// startDetached starts the command in its own session and lets it go.
func startDetached(mk func() *exec.Cmd) {
	cmd := mk()
	detach(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}
