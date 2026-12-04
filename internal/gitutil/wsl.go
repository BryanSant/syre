package gitutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ErrWSLWindowsMount is returned when a WSL worker is asked to use a Windows
// drvfs/9p mount (such as /mnt/c/...) as a workdir or repo checkout.
var ErrWSLWindowsMount = errors.New("windows /mnt mount is not allowed on WSL")

var (
	wslOnce   sync.Once
	wslCached bool
	// isWSL and isWSLWindowsMount are vars so unit tests can simulate WSL on any OS.
	isWSL             = detectWSL
	isWSLWindowsMount = IsWSLWindowsMount
)

// IsWSL reports whether the current process is running inside Windows Subsystem for Linux.
func IsWSL() bool { return isWSL() }

func detectWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	wslOnce.Do(func() {
		if os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" {
			wslCached = true
			return
		}
		if raw, err := os.ReadFile("/proc/version"); err == nil {
			low := strings.ToLower(string(raw))
			if strings.Contains(low, "microsoft") || strings.Contains(low, "wsl") {
				wslCached = true
			}
		}
	})
	return wslCached
}

// IsWSLWindowsMount reports whether p points into a WSL Windows drive mount
// (/mnt/<drive> or /mnt/<drive>/..., where <drive> is a single ASCII letter).
// Such paths cross the 9P/drvfs bridge and are orders of magnitude slower than
// native Linux filesystems.
func IsWSLWindowsMount(p string) bool {
	if p == "" {
		return false
	}
	slashed := filepath.ToSlash(p)
	// Normalize multiple slashes and relative segments while preserving leading slash.
	if !strings.HasPrefix(slashed, "/") {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(slashed))
	if !strings.HasPrefix(clean, "/mnt/") {
		return false
	}
	rest := clean[len("/mnt/"):]
	if len(rest) == 0 {
		return false
	}
	drive := rest[0]
	isLetter := (drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')
	if !isLetter {
		return false
	}
	return len(rest) == 1 || rest[1] == '/'
}
