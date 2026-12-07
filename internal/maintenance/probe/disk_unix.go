//go:build !windows

package probe

import "syscall"

// diskSpace is the size of the filesystem holding path and the bytes available on it to
// unprivileged users (what df shows as Avail).
func diskSpace(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	// Bsize is int64 on Linux and uint32 on macOS; Bavail is int64 on some BSDs.
	bs := uint64(st.Bsize)
	return st.Blocks * bs, uint64(st.Bavail) * bs, nil
}
