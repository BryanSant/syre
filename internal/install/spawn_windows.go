package install

import (
	"os/exec"

	"github.com/BryanSant/syre/internal/executil"
	"golang.org/x/sys/windows"
)

// hideWindow keeps a console child (such as schtasks) from flashing a console/terminal
// window when invoked from a console-less process like the system tray or desktop app.
func hideWindow(cmd *exec.Cmd) {
	executil.HideWindow(cmd)
}

// spawnDetached starts name in a new process group with a hidden console, detached from
// this console, and does not wait for it.
func spawnDetached(name string, args ...string) error {
	cmd := executil.Command(name, args...)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// ScheduleDeleteOnExit spawns a detached cmd.exe that waits briefly for this process to
// exit and then deletes exePath (and emptyDir if empty).
func ScheduleDeleteOnExit(exePath, emptyDir string) error {
	cmdLine, err := BuildWindowsDeleteCmdLine(exePath, emptyDir)
	if err != nil {
		return err
	}
	cmd := executil.Command("cmd.exe")
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	cmd.SysProcAttr.CmdLine = cmdLine
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
