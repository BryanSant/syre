//go:build !darwin && !linux && !windows

package worker

import "io/fs"

// fileID is empty: these systems count hard links each time.
type fileID struct{}

func diskUsage(fi fs.FileInfo) (uint64, fileID, bool) {
	return uint64(max(fi.Size(), 0)), fileID{}, false
}

// onRootVolume: these platforms report no disk figures (vitals_other.go).
func onRootVolume(string) bool { return false }
