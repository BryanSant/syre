//go:build darwin || linux

package worker

import (
	"io/fs"
	"syscall"
)

// fileID identifies a file across hard links (device and inode).
type fileID struct{ dev, ino uint64 }

// diskUsage is the space a file takes (its allocated blocks) and, for a file with more
// than one hard link, its identity, so the walk counts it once.
func diskUsage(fi fs.FileInfo) (uint64, fileID, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return uint64(max(fi.Size(), 0)), fileID{}, false
	}
	id := fileID{dev: uint64(st.Dev), ino: st.Ino} //nolint:gosec // a device number is never negative
	return uint64(max(st.Blocks, 0)) * 512, id, st.Nlink > 1 && !fi.IsDir()
}

// onRootVolume reports whether path is on the volume the heartbeat's disk figures are
// for ("/"): one of the same size, which also holds for the APFS volumes of one container
// and for btrfs subvolumes, which share their free space with the root.
func onRootVolume(path string) bool {
	var root, st syscall.Statfs_t
	if syscall.Statfs("/", &root) != nil || syscall.Statfs(path, &st) != nil {
		return false
	}
	return st.Blocks == root.Blocks && st.Bsize == root.Bsize
}
