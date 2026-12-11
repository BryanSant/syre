//go:build windows

package worker

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// startExecHost starts the command build returns in a new process group with a hidden
// console of its own, outside syred's job when the job allows it (a job ends its
// processes when it is closed; a Scheduled Task runs in one), else inside it: it
// outlives syred and syred's console.
func startExecHost(build func() *exec.Cmd) (*exec.Cmd, error) {
	cmd := build()
	flags(cmd).CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB
	if err := cmd.Start(); err == nil {
		return cmd, nil
	}
	cmd = build()
	flags(cmd).CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	return cmd, cmd.Start()
}

func flags(cmd *exec.Cmd) *syscall.SysProcAttr {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	return cmd.SysProcAttr
}

// reapExecHost does nothing here: Windows keeps no zombie of an ended process.
func reapExecHost(int) {}
