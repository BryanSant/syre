package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A state directory holding a module cache (read-only directories and files) is
// removed whole.
func TestRemoveAllRemovesReadOnlyEntries(t *testing.T) {
	dir, err := os.MkdirTemp(t.TempDir(), "state-")
	if err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "home", "go", "pkg", "mod", "example.com", "m@v1.0.0")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "go.mod"), []byte("module example.com/m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{mod, filepath.Dir(mod)} {
		if err := os.Chmod(p, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	RemoveAll(dir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("state dir still there (%v)", err)
	}
}

// After StateDir, a go command run with HOME faked inside the state directory still
// uses the developer's module and build caches, and writes no telemetry there.
func TestStateDirPinsGoCaches(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOCACHE", "")
	dir, err := StateDir()
	if err != nil {
		t.Fatal(err)
	}
	defer RemoveAll(dir)
	home, err := FakeHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "env", "GOMODCACHE", "GOCACHE")
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "LocalAppData="+home, "XDG_CACHE_HOME=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(out)) {
		if strings.HasPrefix(p, dir) {
			t.Errorf("go cache %s is inside the state dir", p)
		}
	}
	if runtime.GOOS == "windows" {
		return // the telemetry mode lives in %AppData%, which a fake HOME does not move
	}
	cmd = exec.Command("go", "telemetry")
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME=")
	out, err = cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if mode := strings.TrimSpace(string(out)); mode != "off" {
		t.Errorf("go telemetry under the fake home is %q, want off", mode)
	}
}
