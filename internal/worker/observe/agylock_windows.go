//go:build windows

package observe

import (
	"errors"

	"golang.org/x/sys/windows"
)

// agyLockProbe tells whether an agy process holds a conversation's presence lock: agy
// takes an exclusive Win32 byte-range lock on presence/<id>.lock while the conversation
// is open and drops it on exit. The probe asks for a non-blocking shared lock on byte 0
// and drops it at once; ERROR_LOCK_VIOLATION means agy holds the file.
func agyLockProbe(path string) agyLock {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return agyLockUnknown
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return agyLockUnknown // no lock file: an agy that doesn't write one
	}
	defer windows.CloseHandle(h)
	var ov windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return agyLockHeld
		}
		return agyLockUnknown
	}
	_ = windows.UnlockFileEx(h, 0, 1, 0, &ov)
	return agyLockFree
}
