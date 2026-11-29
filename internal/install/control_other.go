//go:build !windows

package install

import (
	"context"
	"errors"
)

// errNoWindowsService means a Windows service was asked for on another OS.
var errNoWindowsService = errors.New("native services exist only on Windows")

func stopWindowsService(context.Context, string) error  { return errNoWindowsService }
func startWindowsService(context.Context, string) error { return errNoWindowsService }
func windowsServicePID(string) (int, bool)              { return 0, false }
