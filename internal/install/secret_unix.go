//go:build !windows

package install

import (
	"fmt"
	"os"
)

// restrictFile makes path readable and writable by its owner only.
func restrictFile(path string) error {
	return os.Chmod(path, 0o600)
}

// RestrictDir makes dir accessible by its owner only.
func RestrictDir(dir string) error {
	return os.Chmod(dir, 0o700)
}

// CheckPrivate reports an error unless only path's owner can access it (no group or
// other permission bits).
func CheckPrivate(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is not private: mode %o", path, perm)
	}
	return nil
}
