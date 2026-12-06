//go:build !linux && !windows

package observe

// procGone is the cheap exit check where one exists (Linux); elsewhere an exit is seen
// when the process table is listed again.
func procGone(int) bool { return false }
