package install

import (
	"github.com/BryanSant/syre/internal/executil"
	"golang.org/x/sys/windows"
)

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
