//go:build !windows

package observe

import (
	"errors"
	"syscall"
)

// pidGone reports that pid no longer runs: no such process, or (Linux) a zombie. It is
// the registry's cheap check of live sessions' processes between discoveries.
func pidGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return true
	}
	return procGone(pid)
}
