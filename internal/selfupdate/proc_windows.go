//go:build windows

package selfupdate

import (
	"errors"
	"os"

	"github.com/BryanSant/syre/internal/install"
)

// removeSelfCopy removes the saved old binary the helper runs from: Windows cannot
// delete a running .exe, so a detached cmd.exe deletes it once the helper has exited.
func removeSelfCopy(path string) {
	if os.Remove(path) == nil {
		return
	}
	_ = install.ScheduleDeleteOnExit(path, "")
}

func execSelf(string, []string, []string) error {
	return errors.New("exec is not available on Windows")
}
