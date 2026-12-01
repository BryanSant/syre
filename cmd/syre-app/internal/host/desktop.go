package host

import "strings"

// SupportsGTK4TitleBar reports whether the current Linux desktop session
// natively uses GTK 4 client-side decorations / header bars (GNOME, Budgie,
// Pantheon), so syre-app can draw its title bar in the web view.
//
// It inspects XDG_CURRENT_DESKTOP (colon-separated tokens) and falls back to
// XDG_SESSION_DESKTOP. GTK_CSD=0 and SYRE_APP_CSD=0 disable it; SYRE_APP_CSD=1
// forces it on for testing.
func SupportsGTK4TitleBar(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	switch strings.TrimSpace(getenv("SYRE_APP_CSD")) {
	case "0":
		return false
	case "1":
		return true
	}
	if strings.TrimSpace(getenv("GTK_CSD")) == "0" {
		return false
	}

	if current := strings.TrimSpace(getenv("XDG_CURRENT_DESKTOP")); current != "" {
		matched := false
		for _, raw := range strings.Split(current, ":") {
			tok := strings.ToLower(strings.TrimSpace(raw))
			switch tok {
			case "gnome-flashback":
				return false
			case "gnome", "budgie", "pantheon":
				matched = true
			}
		}
		return matched
	}

	switch strings.ToLower(strings.TrimSpace(getenv("XDG_SESSION_DESKTOP"))) {
	case "gnome", "gnome-wayland", "gnome-xorg",
		"ubuntu", "ubuntu-wayland", "ubuntu-xorg",
		"pop", "budgie", "budgie-desktop", "pantheon":
		return true
	default:
		return false
	}
}

// DoubleClickAction is the window action for a title bar double click,
// matching GTK's gtk-titlebar-double-click setting.
type DoubleClickAction int

const (
	DoubleClickNone DoubleClickAction = iota
	DoubleClickToggleMaximize
	DoubleClickMinimize
)

// ParseDoubleClickAction parses GtkSettings' gtk-titlebar-double-click value.
func ParseDoubleClickAction(setting string) DoubleClickAction {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "", "toggle-maximize", "toggle-maximize-horizontally", "toggle-maximize-vertically":
		return DoubleClickToggleMaximize
	case "minimize":
		return DoubleClickMinimize
	default:
		return DoubleClickNone
	}
}
