package openeditor

import (
	"os/exec"
	"syscall"

	"github.com/BryanSant/syre/internal/executil"
)

// detach starts the editor in its own process group, so a console Ctrl+C or Ctrl+Break
// sent to the hub does not reach the user's editor, and suppresses console windows for
// .cmd/.bat editor wrappers without hiding GUI editor windows.
func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
	executil.NoConsole(cmd)
}
