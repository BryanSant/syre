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
// signal for console-less children (taskkill without /F only asks windowed processes to
// close, and the rest refuse), so both stages kill the tree: the soft stage is the one
// that runs while the leader is alive, and taskkill /T walks the tree from it.
func KillGroup(cmd *exec.Cmd, hard bool) {
	if cmd.Process == nil {
		return
	}
	kill := executil.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))
	if err := kill.Run(); err != nil && hard {
		_ = cmd.Process.Kill()
	}
}
