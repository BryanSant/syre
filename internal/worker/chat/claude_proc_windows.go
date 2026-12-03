//go:build windows

package chat

import (
	"os/exec"
	"syscall"

	"github.com/BryanSant/syre/internal/executil"
)

// ccSetProcGroup gives the child its own process group so console signals aimed at
// syred do not reach it, and keeps it from flashing a console window.
func ccSetProcGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
	executil.HideWindow(cmd)
}

// ccSignalGroup terminates the process (Windows has no SIGTERM for console children).
func ccSignalGroup(cmd *exec.Cmd, _ bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
