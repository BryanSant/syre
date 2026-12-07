//go:build windows

package probe

import "golang.org/x/sys/windows"

// diskSpace is the size of the volume holding path and the bytes available on it to
// this user.
func diskSpace(path string) (total, free uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var avail, size, all uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &size, &all); err != nil {
		return 0, 0, err
	}
	return size, avail, nil
}
