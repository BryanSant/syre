package main

import (
	"os/exec"
	"syscall"

	"github.com/BryanSant/syre/internal/executil"
	"golang.org/x/sys/windows"
)

// detach starts cmd with a hidden console and outside this process group, so it outlives
// `syre open` and never flashes a terminal window.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	executil.HideWindow(cmd)
}
