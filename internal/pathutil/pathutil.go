// Package pathutil compares file system paths the way the host OS resolves them.
package pathutil

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Equal reports whether a and b name the same path once cleaned, without
// touching the file system: case-insensitively on Windows and macOS, whose
// default file systems ignore case, and exactly elsewhere. Forward slashes
// count as separators on Windows. An empty path names nothing and equals
// no path.
func Equal(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return equalClean(clean(a), clean(b))
}

// SameDir reports whether a and b name the same file or directory, also
// through symlinks (macOS's /var is /private/var): Equal, or Equal once each
// path that exists is resolved.
func SameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := clean(a), clean(b)
	if equalClean(ca, cb) {
		return true
	}
	return equalClean(resolve(ca), resolve(cb))
}

func clean(p string) string { return filepath.Clean(filepath.FromSlash(p)) }

func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func equalClean(a, b string) bool {
	if foldsCase {
		return strings.EqualFold(a, b)
	}
	return a == b
}

const foldsCase = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// ParentOf is the directory holding p, a path on some machine of the fleet: either
// separator ends a segment, whatever this OS uses (filepath.Dir would not split a
// Windows path on Linux). A path with no parent is returned as it is.
func ParentOf(p string) string {
	i := strings.LastIndexAny(p, `/\`)
	if i <= 0 {
		return p
	}
	return p[:i]
}
