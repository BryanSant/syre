package syrehome

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// A process whose working directory is in the Syre home keeps Windows from deleting the
// home (a directory that is a process's current directory is open in that process), and
// so does every process it starts, which inherits it: `syre uninstall --purge` would
// remove everything in the home but the home itself. So nothing Syre starts runs there:
// the hub's logon service and `syre open` start the hub in the user's home directory,
// the tray and the app window start there too, and the long-running processes (`syre
// serve`, `syred run`, `syre tray`, `syre app`) move out of the home with LeaveHome when
// they were started inside it anyway (by hand, or by a service definition of an older
// build).

// StartDir is the working directory Syre starts its long-running processes in: the
// user's home directory ("" when it is unknown: the caller's own then).
func StartDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// LeaveHome changes this process's working directory to StartDir when it is home or
// inside it, and returns the directory it moved to ("" when it stayed). Call it once
// every relative path the process was given is absolute.
func LeaveHome(home string) string {
	cwd, err := os.Getwd()
	if err != nil || home == "" || !(Within(cwd, home) || Within(resolved(cwd), resolved(home))) {
		return ""
	}
	to := StartDir()
	if to == "" || Within(to, home) || os.Chdir(to) != nil {
		return ""
	}
	return to
}

// resolved is path with its symlinks resolved (path itself when that fails).
func resolved(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return path
}

// Within reports whether path is dir or inside it (case-insensitively on Windows and
// macOS).
func Within(path, dir string) bool {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		path, dir = strings.ToLower(path), strings.ToLower(dir)
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
