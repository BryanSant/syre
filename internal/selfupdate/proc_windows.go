//go:build windows

package selfupdate

import (
	"errors"
	"os"
	"syscall"

	"github.com/BryanSant/syre/internal/install"
	"golang.org/x/sys/windows"
)

func spawnDetached(name string, args ...string) error {
	cmd := spawnPlain(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_BREAKAWAY_FROM_JOB,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		// A job that does not allow breakaway (some Task Scheduler jobs): start inside it.
		cmd = spawnPlain(name, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
			HideWindow:    true,
		}
		if err := cmd.Start(); err != nil {
			return err
		}
	}
	return cmd.Process.Release()
}

// removeSelfCopy removes the saved old binary the helper runs from: Windows cannot
// delete a running .exe, so a detached cmd.exe deletes it once the helper has exited.
func removeSelfCopy(path string) {
	if os.Remove(path) == nil {
		return
	}
	_ = install.ScheduleDeleteOnExit(path, "")
}

func execSelf(string, []string, []string) error {
	return errors.New("exec is not available on Windows")
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}
