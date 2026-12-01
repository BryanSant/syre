package tray

import "golang.org/x/sys/windows"

// desktopSession: not session 0 (services), where there is no desktop.
func desktopSession() bool {
	var id uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &id); err != nil {
		return true
	}
	return id != 0
}
