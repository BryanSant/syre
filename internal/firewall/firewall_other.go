//go:build !windows && !darwin && !linux

package firewall

import (
	"fmt"
	"runtime"
)

func Detect(_ string, port int) Status {
	return Status{
		OS:       runtime.GOOS,
		Firewall: "unknown",
		State:    StateUnknown,
		Port:     port,
		Summary:  "Firewall detection is not supported on " + runtime.GOOS,
	}
}

func Open(_ string, port int, _ OpenOptions) error {
	return fmt.Errorf("automated firewall configuration is not supported on %s; open TCP port %d manually", runtime.GOOS, port)
}
