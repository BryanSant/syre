//go:build !windows

package atomicfile

// transient is always false here: a rename over a file other processes have open
// succeeds on Unix.
func transient(error) bool { return false }
