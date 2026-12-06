//go:build !linux

package deploy

import (
	"context"
	"runtime"
)

// platformRefusal is why this machine cannot apply deploys: deploy targets are Linux
// machines (systemd user units) through container services (docs/design/factory.md).
func platformRefusal() string {
	return "syred applies deploys on Linux machines only (systemd user units); this machine runs " + runtime.GOOS
}

// defaultUnitDir is unused off Linux.
func defaultUnitDir() string { return "" }

// managerOOMAdj is unknown off Linux.
func managerOOMAdj(context.Context, Runner) (int, bool) { return 0, false }
