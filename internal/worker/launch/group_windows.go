//go:build windows

package launch

import (
	"os/exec"
	"strconv"
	"syscall"

	"github.com/BryanSant/syre/internal/executil"
)

// SetGroup starts the child in a new process group (no console Ctrl+C propagation)
// without flashing a console window.
func SetGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
	executil.HideWindow(cmd)
}

// KillGroup terminates the child and its descendants. Windows has no graceful group
// signal for console-less children, so both stages kill the tree.
func KillGroup(cmd *exec.Cmd, hard bool) {
	if cmd.Process == nil {
		return
	}
	args := []string{"/T", "/PID", strconv.Itoa(cmd.Process.Pid)}
	if hard {
		args = append([]string{"/F"}, args...)
	}
	kill := executil.Command("taskkill", args...)
	if err := kill.Run(); err != nil && hard {
		_ = cmd.Process.Kill()
	}
}
