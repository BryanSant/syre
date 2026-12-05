//go:build windows

package syrehome

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// RuntimeDir is this user's runtime directory, %LOCALAPPDATA%\Syre\run, from the known
// folder rather than the variable ("" when Windows cannot say where it is).
func RuntimeDir() string {
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || local == "" {
		return ""
	}
	return filepath.Join(local, "Syre", RuntimeDirName)
}

// EnsureRuntimeDir creates dir. It is in the user's profile, which other standard users
// cannot write; the caller gives it the owner-only DACL (install.RestrictDir).
func EnsureRuntimeDir(dir string) error { return os.MkdirAll(dir, 0o700) }

// CheckRuntimeDir has nothing to check on Windows: nobody else can create the
// directory in the user's profile.
func CheckRuntimeDir(string) error { return nil }
