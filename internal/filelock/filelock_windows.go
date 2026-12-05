//go:build windows

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockOffsetHigh puts the locked byte far beyond any content (offset 2^40): a
// LockFileEx range blocks reads and writes of those bytes by other handles, and the
// content (the owner) must stay readable to them.
const lockOffsetHigh = 1 << 8

// lock takes LockFileEx on one byte at 2^40. The lock belongs to this handle: another
// handle on the same file, in this process or another, is excluded too.
func lock(f *os.File) (func(), error) {
	ol := &windows.Overlapped{OffsetHigh: lockOffsetHigh}
	h := windows.Handle(f.Fd())
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = windows.UnlockFileEx(h, 0, 1, 0, ol) }, nil
}
