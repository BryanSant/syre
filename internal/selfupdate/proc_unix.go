//go:build !windows

package selfupdate

import (
	"errors"
	"os"
	"syscall"
)

func spawnDetached(name string, args ...string) error {
	cmd := spawnPlain(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// removeSelfCopy removes the saved old binary the helper runs from (Unix unlinks a
// running file).
func removeSelfCopy(path string) { _ = os.Remove(path) }

func execSelf(exe string, argv, env []string) error { return syscall.Exec(exe, argv, env) }

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
