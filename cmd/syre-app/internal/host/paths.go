// Package host is the part of the Linux desktop app (cmd/syre-app) that does not touch
// GTK: where it keeps its files, the single-instance socket, the window's saved state,
// the page's message bridge, the navigation rules and desktop notifications. It is
// plain Go, so its tests run on any OS.
package host

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// Env is how the host reads its environment (tests pass a map's lookup).
type Env func(string) string

// Dirs are the per-user directories the app keeps its files in.
type Dirs struct {
	State string // $XDG_STATE_HOME/syre: window.json
	Data  string // $XDG_DATA_HOME/syre/webkit: cookies, local storage
	Cache string // $XDG_CACHE_HOME/syre/webkit
}

// UserDirs resolves the XDG base directories, with their defaults under the user's home
// directory.
func UserDirs(getenv Env, userHome string) Dirs {
	xdg := func(env, def string) string {
		if v := getenv(env); filepath.IsAbs(v) {
			return v
		}
		return filepath.Join(userHome, def)
	}
	return Dirs{
		State: filepath.Join(xdg("XDG_STATE_HOME", ".local/state"), "syre"),
		Data:  filepath.Join(xdg("XDG_DATA_HOME", ".local/share"), "syre", "webkit"),
		Cache: filepath.Join(xdg("XDG_CACHE_HOME", ".cache"), "syre", "webkit"),
	}
}

// SocketPath is the single-instance socket of the app for the Syre home syreHome:
// $XDG_RUNTIME_DIR/syre-app-<hash>.sock. Without XDG_RUNTIME_DIR it goes in the temp
// directory, with the user id in its name.
func SocketPath(getenv Env, syreHome string, uid int) string {
	name := "syre-app-" + HomeHash(syreHome) + ".sock"
	if dir := getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
		return filepath.Join(dir, name)
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("syre-app-%d-%s.sock", uid, HomeHash(syreHome)))
}

// HomeHash is a short, stable name for a Syre home: the first 12 hex digits of the
// SHA-256 of its cleaned path.
func HomeHash(syreHome string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(syreHome)))
	return hex.EncodeToString(sum[:6])
}
