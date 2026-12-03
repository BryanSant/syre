//go:build !windows

package executil

import "os/exec"

// HideWindow is a no-op on non-Windows platforms.
func HideWindow(*exec.Cmd) {}

// NoConsole is a no-op on non-Windows platforms.
func NoConsole(*exec.Cmd) {}
