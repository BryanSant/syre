//go:build windows

package tray

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS
	cmd.SysProcAttr.HideWindow = true
}

// startDetached starts the command outside this process's job when the job allows it
// (a Scheduled Task's job is ended with the task, and the tray must outlive syred), else
// inside it.
func startDetached(mk func() *exec.Cmd) {
	cmd := mk()
	detach(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	if err := cmd.Start(); err != nil {
		cmd = mk()
		detach(cmd)
		if cmd.Start() != nil {
			return
		}
	}
	_ = cmd.Process.Release()
}

// hideWindow keeps a console program the tray runs (syre tray-status) from flashing a
// console window.
func hideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	cmd.SysProcAttr.HideWindow = true
}
