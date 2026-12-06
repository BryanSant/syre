//go:build linux

package deploy

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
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

// managerOOMAdj reads the oom_score_adj of this user's systemd manager
// (user@<uid>.service), which its units cannot go below; false when it cannot be read.
func managerOOMAdj(ctx context.Context, run Runner) (int, bool) {
	out, err := run.Run(ctx, "systemctl", "show", fmt.Sprintf("user@%d.service", os.Getuid()), "--property=MainPID", "--value")
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid))
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return v, err == nil
}
