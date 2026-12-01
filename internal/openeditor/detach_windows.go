package openeditor

import (
	"os/exec"
	"syscall"
)

// detach starts the editor in its own process group, so a console Ctrl+C or Ctrl+Break
// sent to the hub does not reach the user's editor.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}
