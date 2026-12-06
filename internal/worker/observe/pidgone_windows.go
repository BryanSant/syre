//go:build windows

package observe

import (
	"errors"
	"golang.org/x/sys/windows"
)

// pidGone reports that pid no longer runs (it can't be opened, or it has an exit code):
// the registry's cheap check of live sessions' processes between discoveries.
func pidGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Access denied means it exists (another user's); anything else: gone.
		return !errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code != 259 // STILL_ACTIVE
}
