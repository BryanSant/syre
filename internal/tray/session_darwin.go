package tray

import (
	"os/exec"
	"strings"
)

// desktopSession: the process runs in the logged-in user's Aqua session (a LaunchAgent
// or a terminal there), not over SSH or in a background session.
func desktopSession() bool {
	out, err := exec.Command("launchctl", "managername").Output()
	return err == nil && strings.TrimSpace(string(out)) == "Aqua"
}
