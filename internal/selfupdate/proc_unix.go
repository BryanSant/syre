//go:build !windows

package selfupdate

import (
	"os"
	"syscall"
)

// removeSelfCopy removes the saved old binary the helper runs from (Unix unlinks a
// running file).
func removeSelfCopy(path string) { _ = os.Remove(path) }

func execSelf(exe string, argv, env []string) error { return syscall.Exec(exe, argv, env) }
