package host

import (
	"strings"

	"github.com/BryanSant/syre/internal/desktop"
)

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

// WebKitContextMenuAction stock enum values for spelling (WebKitContextMenuActions.h;
// identical across webkit2gtk-4.x and webkitgtk-6.0).
const (
	WebKitActionSpellingGuess  int32 = 21 // WEBKIT_CONTEXT_MENU_ACTION_SPELLING_GUESS
	WebKitActionNoGuessesFound int32 = 22 // WEBKIT_CONTEXT_MENU_ACTION_NO_GUESSES_FOUND
	WebKitActionIgnoreSpelling int32 = 23 // WEBKIT_CONTEXT_MENU_ACTION_IGNORE_SPELLING
	WebKitActionLearnSpelling  int32 = 24 // WEBKIT_CONTEXT_MENU_ACTION_LEARN_SPELLING
)

// ClassifyWebKitContextMenuAction maps a WebKitGTK context menu item to the shared
// spelling filter classification.
func ClassifyWebKitContextMenuAction(action int32, isSeparator bool) desktop.MenuItemKind {
	if isSeparator {
		return desktop.MenuItemSeparator
	}
	switch action {
	case WebKitActionSpellingGuess, WebKitActionNoGuessesFound, WebKitActionIgnoreSpelling, WebKitActionLearnSpelling:
		return desktop.MenuItemSpelling
	default:
		return desktop.MenuItemOther
	}
}

// SpellCheckLanguages derives WebKitGTK / Enchant spell-checking language codes
// (e.g. "en_US") from POSIX locale environment variables, falling back to ["en_US"].
func SpellCheckLanguages(getenv func(string) string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		for _, tok := range strings.Split(raw, ":") {
			tok = strings.TrimSpace(tok)
			if i := strings.IndexAny(tok, ".@"); i >= 0 {
				tok = tok[:i]
			}
			tok = strings.ReplaceAll(tok, "-", "_")
			if tok == "" || strings.EqualFold(tok, "C") || strings.EqualFold(tok, "POSIX") {
				continue
			}
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				out = append(out, tok)
			}
		}
	}
	if getenv != nil {
		for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG", "LANGUAGE"} {
			if v := strings.TrimSpace(getenv(key)); v != "" {
				add(v)
				if len(out) > 0 && key != "LANGUAGE" {
					break
				}
			}
		}
	}
	if len(out) == 0 {
		return []string{"en_US"}
	}
	return out
}
