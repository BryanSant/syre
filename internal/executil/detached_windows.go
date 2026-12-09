//go:build windows

package executil

import "golang.org/x/sys/windows"

// ProcessAlive reports whether a process with pid exists (and has not exited).
func ProcessAlive(pid int) bool {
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

// SpawnDetached starts name with a hidden console in a new process group, outside this
// process's job when the job allows it (a Scheduled Task's job ends with the task), else
// inside it, and does not wait for it.
func SpawnDetached(name string, args ...string) error {
	cmd := Command(name, args...)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB
	if err := cmd.Start(); err != nil {
		cmd = Command(name, args...)
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
		if err := cmd.Start(); err != nil {
			return err
		}
	}
	return cmd.Process.Release()
}
