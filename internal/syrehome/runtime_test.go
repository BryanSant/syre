package syrehome

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testWorker = "01890a5d-ac96-774b-bcce-b302099a8057"

// The socket's name does not grow with the home: a deep home gets as short a path as
// a shallow one, and it fits every OS's limit.
func TestSocketKeyIsShortAndDistinct(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("a-very-long-directory-name/", 8), ".syre")
	shallow := filepath.Join(t.TempDir(), ".syre")
	k1, k2 := SocketKey(deep, testWorker), SocketKey(shallow, testWorker)
	if len(k1) != 20 || len(k2) != 20 {
		t.Fatalf("keys %q %q: want 20 hex digits", k1, k2)
	}
	if k1 == k2 {
		t.Fatal("two homes share a socket")
	}
	if SocketKey(shallow, "01890a5d-ac96-774b-bcce-b302099a8058") == k2 {
		t.Fatal("two identities in one home share a socket")
	}
	if SocketKey(shallow+string(filepath.Separator), testWorker) != k2 {
		t.Fatal("the same home spelled with a trailing separator must give the same key")
	}
	if runtime.GOOS == "windows" && SocketKey(strings.ToUpper(shallow), testWorker) != k2 {
		t.Fatal("Windows paths are case-insensitive: the key must be too")
	}
	dir := RuntimeDir()
	if dir == "" {
		t.Fatal("no runtime directory")
	}
	if p := filepath.Join(dir, k1+".sock"); len(p) > MaxSocketPath(runtime.GOOS) {
		t.Fatalf("socket path %s is %d bytes, over %d", p, len(p), MaxSocketPath(runtime.GOOS))
	}
}

// sun_path is 104 bytes on macOS and 108 on Linux and Windows, each with its NUL (Go's
// syscall package refuses a longer name with EINVAL).
func TestMaxSocketPath(t *testing.T) {
	for goos, want := range map[string]int{"darwin": 103, "freebsd": 103, "linux": 107, "windows": 107} {
		if got := MaxSocketPath(goos); got != want {
			t.Errorf("MaxSocketPath(%s) = %d, want %d", goos, got, want)
		}
	}
}
