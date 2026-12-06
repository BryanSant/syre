//go:build linux

package deploy

import (
	"os/user"
	"path/filepath"
)

// platformRefusal is why this machine cannot apply deploys ("" it can: Linux, with a
// systemd user manager, which preflight checks).
func platformRefusal() string { return "" }

// defaultUnitDir is where the user's systemd manager reads its units:
// ~/.config/systemd/user of the user's home as the system knows it (passwd), not
// syred's $HOME, which a service manager or a test may have changed.
func defaultUnitDir() string {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		return ""
	}
	return filepath.Join(u.HomeDir, ".config", "systemd", "user")
}
