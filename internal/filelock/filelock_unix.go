//go:build !windows

package filelock

import (
	"errors"
	"os"
	"syscall"
)

// removeWhileHeld: an open (and locked) file can be removed (Lock.Remove).
const removeWhileHeld = true

// lock flocks the whole file. flock locks belong to the open file description, so a
// second open of the same file, in this process or another, is excluded too.
func lock(f *os.File) (func(), error) {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }, nil
}

// removing reports whether an open failed because another process is removing the file
// at that instant: never on Unix, where removal is atomic.
func removing(error) bool { return false }
