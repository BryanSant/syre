//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package observe

import (
	"errors"
	"os"
	"syscall"
)

// agyLockProbe tells whether an agy process holds a conversation's presence lock: agy
// takes an exclusive flock on presence/<id>.lock while the conversation is open and
// drops it on exit. The probe asks for a shared lock without waiting and drops it at
// once; it fails while agy holds the file.
func agyLockProbe(path string) agyLock {
	f, err := os.Open(path)
	if err != nil {
		return agyLockUnknown // no lock file: an agy that doesn't write one
	}
	defer f.Close()
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return agyLockHeld
		}
		return agyLockUnknown
	}
	_ = syscall.Flock(fd, syscall.LOCK_UN)
	return agyLockFree
}
