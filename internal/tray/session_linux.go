package tray

import (
	"os"
	"path/filepath"
)

// desktopSession: a session D-Bus is there (the tray itself checks for a
// StatusNotifierWatcher, and exits quietly without one).
func desktopSession() bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return true
	}
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		if _, err := os.Stat(filepath.Join(rt, "bus")); err == nil {
			return true
		}
	}
	return false
}
