package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/syrehome"
)

// The socket lives in the user's runtime directory under a key of the home and the
// identity: a home of any depth gets a path this OS can listen on (a deep home used to
// make syred exit at once), and the old location in the home is not used.
func TestLocalSocketPathDoesNotGrowWithTheHome(t *testing.T) {
	deep := filepath.Join(t.TempDir(), strings.Repeat("nested-directory-", 12), ".syre")
	path := LocalSocketPath(deep, localTestID)
	if path == "" {
		t.Fatal("no socket path")
	}
	if filepath.Dir(path) != syrehome.RuntimeDir() {
		t.Fatalf("socket %s is not in the runtime directory %s", path, syrehome.RuntimeDir())
	}
	if strings.HasPrefix(path, deep) {
		t.Fatalf("socket %s is still in the home", path)
	}
	if len(path) > syrehome.MaxSocketPath(runtime.GOOS) {
		t.Fatalf("socket path %s is %d bytes", path, len(path))
	}
	if LocalSocketPath(deep, "not-a-uuid") != "" {
		t.Fatal("a malformed id must give no path")
	}
	if got := LinkStatusPath(deep, localTestID); got != filepath.Join(deep, "run", localTestID+".link.json") {
		t.Fatalf("link status %s: it stays in the home", got)
	}
}

// listenLocal accepts a path of exactly the OS's limit and refuses one byte more with a
// message that says so (Go's own error would be a bare "invalid argument").
func TestListenLocalPathLimit(t *testing.T) {
	max := syrehome.MaxSocketPath(runtime.GOOS)
	base, err := os.MkdirTemp("", "kl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	dir := filepath.Join(base, "r")
	sockPath := func(n int) string {
		name := strings.Repeat("s", n-len(dir)-1)
		return filepath.Join(dir, name)
	}
	if len(dir)+10 > max {
		t.Skipf("temp dir %s is too long to test the boundary", dir)
	}
	at := sockPath(max)
	if len(at) != max {
		t.Fatalf("built %d bytes, want %d", len(at), max)
	}
	ln, err := listenLocal(at)
	if err != nil {
		t.Fatalf("a %d-byte path must be accepted: %v", max, err)
	}
	_ = ln.Close()
	over := sockPath(max + 1)
	_, err = listenLocal(over)
	if err == nil || !strings.Contains(err.Error(), "over the") {
		t.Fatalf("a %d-byte path must be refused clearly: %v", max+1, err)
	}
}
