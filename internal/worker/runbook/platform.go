package runbook

import "runtime"

// platformRefusal is why this machine cannot apply runbooks: runbook targets are Linux
// machines, like deploy targets (privileged steps use sudo -n; internal/elevate is
// Windows' UAC prompt, which needs a person at the desktop).
func platformRefusal() string {
	if runtime.GOOS == "linux" {
		return ""
	}
	return "syred applies runbooks on Linux machines only; this machine runs " + runtime.GOOS
}
