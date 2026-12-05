//go:build windows

package atomicfile

import (
	"errors"

	"golang.org/x/sys/windows"
)

// transient reports whether a rename failed because another process has the source or
// the target open without delete sharing (a sharing violation, or access denied: what
// MoveFileEx returns for a target open elsewhere) or has a delete pending on it. These
// pass as soon as that process lets go.
func transient(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_DELETE_PENDING)
}
