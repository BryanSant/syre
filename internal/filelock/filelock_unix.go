//go:build !windows

package filelock

import (
	"errors"
	"os"
	"syscall"
)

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
