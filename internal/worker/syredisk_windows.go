//go:build windows

package worker

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// fileID is empty: Windows hard links are rare and counted each time, so files need no key.
type fileID struct{}

// diskUsage is a file's size (Windows lists it with the directory). Hard links are rare
// there and counted each time.
func diskUsage(fi fs.FileInfo) (uint64, fileID, bool) {
	return uint64(max(fi.Size(), 0)), fileID{}, false
}

// onRootVolume reports whether path is on the system drive, the volume the heartbeat's
// disk figures are for (vitals_windows.go).
func onRootVolume(path string) bool {
	drive := os.Getenv("SystemDrive")
	if drive == "" {
		drive = "C:"
	}
	return strings.EqualFold(filepath.VolumeName(path), drive)
}
