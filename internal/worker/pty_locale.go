//go:build !windows

package worker

import "strings"

// utf8LocaleEnv returns the entries to add to env (a process environment, later entries
// win) so that programs on a Syre PTY decode their input as UTF-8. The browser terminal
// always sends UTF-8, but a daemon started by launchd, systemd or ssh often has no
// locale at all, and in the C locale shells mangle non-ASCII input: zsh's line editor
// turns each byte of "é" into "?", and macOS's bash 3.2 reads the bytes as Meta keys.
//
// When the effective character-type locale (LC_ALL, else LC_CTYPE, else LANG) is not
// UTF-8, LC_CTYPE is set to the platform's UTF-8 C locale; the other categories (and
// so messages, collation and number formats) are left alone. A non-empty LC_ALL is an
// explicit override of every category and is respected.
func utf8LocaleEnv(env []string, goos string) []string {
	lookup := func(key string) string {
		v := ""
		for _, kv := range env {
			if k, val, ok := strings.Cut(kv, "="); ok && k == key {
				v = val
			}
		}
		return v
	}
	if lookup("LC_ALL") != "" {
		return nil
	}
	ctype := lookup("LC_CTYPE")
	if ctype == "" {
		ctype = lookup("LANG")
	}
	low := strings.ToLower(ctype)
	if strings.Contains(low, "utf-8") || strings.Contains(low, "utf8") {
		return nil
	}
	if goos == "darwin" {
		// macOS has no C.UTF-8; "UTF-8" is what Terminal.app sets.
		return []string{"LC_CTYPE=UTF-8"}
	}
	return []string{"LC_CTYPE=C.UTF-8"}
}
