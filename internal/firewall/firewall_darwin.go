//go:build darwin

package firewall

import (
	"fmt"
	"os/exec"
	"strings"
)

const socketfilterfw = "/usr/libexec/ApplicationFirewall/socketfilterfw"

// Detect checks macOS Application Firewall state without sudo.
func Detect(exePath string, port int) Status {
	globalOut, _ := exec.Command(socketfilterfw, "--getglobalstate").CombinedOutput()
	listOut, _ := exec.Command(socketfilterfw, "--listapps").CombinedOutput()
	return parseDarwinFirewallStatus(string(globalOut), string(listOut), port, exePath)
}

// Open allows exePath through the macOS Application Firewall via sudo socketfilterfw.
func Open(exePath string, port int, _ OpenOptions) error {
	st := Detect(exePath, port)
	if st.State == StateInactive || st.State == StateAllowed {
		return nil
	}
	if strings.TrimSpace(exePath) == "" {
		return fmt.Errorf("cannot locate syre binary path")
	}
	cmd := exec.Command("sudo", socketfilterfw, "--add", exePath, "--unblockapp", exePath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("socketfilterfw failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}
