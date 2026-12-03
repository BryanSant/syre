//go:build windows

package executil

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// HideWindow configures cmd so that neither it nor any console descendants
// allocate a visible console/terminal window on Windows. It preserves any
// existing SysProcAttr fields (such as CREATE_NEW_PROCESS_GROUP or
// CREATE_BREAKAWAY_FROM_JOB) and clears DETACHED_PROCESS, which is mutually
// exclusive with CREATE_NO_WINDOW.
func HideWindow(cmd *exec.Cmd) {
	NoConsole(cmd)
	if cmd == nil {
		return
	}
	cmd.SysProcAttr.HideWindow = true
}

// NoConsole sets CREATE_NO_WINDOW (and clears DETACHED_PROCESS) on cmd without
// setting HideWindow (SW_HIDE). Use this for launching GUI applications that
// might be wrapped by a .cmd/.bat launcher.
func NoConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags &^= windows.DETACHED_PROCESS
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}
