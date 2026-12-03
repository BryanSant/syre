// Package executil wraps os/exec command construction so child processes never
// flash console/terminal windows on Windows.
package executil

import (
	"context"
	"os/exec"
)

// Command returns exec.Command(name, args...) configured to suppress any console
// window on Windows (CREATE_NO_WINDOW + HideWindow).
func Command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	HideWindow(cmd)
	return cmd
}

// CommandContext returns exec.CommandContext(ctx, name, args...) configured to
// suppress any console window on Windows (CREATE_NO_WINDOW + HideWindow).
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	HideWindow(cmd)
	return cmd
}

// CommandNoConsole returns exec.Command(name, args...) configured with
// CREATE_NO_WINDOW (without HideWindow/SW_HIDE) on Windows. Use this when
// launching GUI applications (such as browsers or editors) that may be invoked
// through a .cmd/.bat wrapper: the wrapper's console is suppressed without
// passing SW_HIDE to the GUI application's main window.
func CommandNoConsole(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	NoConsole(cmd)
	return cmd
}

// CommandContextNoConsole returns exec.CommandContext(ctx, name, args...)
// configured with CREATE_NO_WINDOW (without HideWindow/SW_HIDE) on Windows.
func CommandContextNoConsole(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	NoConsole(cmd)
	return cmd
}
