//go:build !windows

package syrehome

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// RuntimeDir is this user's runtime directory, /tmp/syre-<uid> ("" when the user id is
// unknown). /tmp is named directly, not $TMPDIR: an SSH session and a service see
// different ones on macOS.
func RuntimeDir() string {
	uid := os.Getuid()
	if uid < 0 {
		return ""
	}
	return "/tmp/syre-" + strconv.Itoa(uid)
}

// EnsureRuntimeDir creates dir (0700) when it is missing, refuses one that is not this
// user's own directory, and makes it owner-only.
func EnsureRuntimeDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := checkOwned(dir); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// CheckRuntimeDir refuses a runtime directory another user could have planted or can
// open: it must be a directory (not a symlink), owned by this user, with no group or
// other permission bits. /tmp is shared, so the daemon checks before it listens and the
// hub and `syred attach` before they dial.
func CheckRuntimeDir(dir string) error {
	if err := checkOwned(dir); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return runtimeDirError(dir, fmt.Sprintf("others can open it (mode %o)", perm))
	}
	return nil
}

func checkOwned(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return runtimeDirError(dir, "it is not a directory")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return runtimeDirError(dir, fmt.Sprintf("it belongs to uid %d, not to you (uid %d)", st.Uid, os.Getuid()))
	}
	return nil
}

func runtimeDirError(dir, why string) error {
	return fmt.Errorf("refusing to use %s for syred's socket: %s; remove it (another user may have made it) and start syred again", dir, why)
}
