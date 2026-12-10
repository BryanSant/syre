// Package testenv isolates a test binary from the developer's machine: the TestMain of
// a package whose tests start hubs or daemons calls Main.
package testenv

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/secrets"
)

// Main runs m with its state, config, credentials, work roots and secret key in a fresh
// temporary directory, so hubs and daemons the tests start never write into the source
// tree or the developer's ~/.syre, never read the developer's CLI credentials, and never
// find (and install, restarting it) the developer's real syred. It returns m's exit code.
func Main(m *testing.M) int {
	dir, err := StateDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer RemoveAll(dir)
	// Tests that fake HOME must not find the developer's XDG directories instead.
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		os.Unsetenv(k)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "create test work dir:", err)
		return 1
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	for k, v := range map[string]string{
		"SYRE_STATE_DIR":               dir,
		"SYRE_SYRED_PATH":              filepath.Join(dir, "no-syred"),
		"SYRE_ATTACHMENTS_DIR":         filepath.Join(dir, "attachments"),
		"SYRE_DISABLE_AGENT_DISCOVERY": "1",
		"SYRE_ALLOWED_ROOTS":           work,
		"SYRE_CHECKOUT_ROOTS":          work,
		"SYRE_CONFIG_DIR":              filepath.Join(dir, "config"),
		secrets.KeyEnv:                 base64.StdEncoding.EncodeToString(key),
	} {
		os.Setenv(k, v)
	}
	return m.Run()
}

// StateDir creates a test binary's throwaway state directory, after pinning the go
// command's module and build caches to the developer's own: a test that fakes HOME
// inside the state directory and runs go (go list, go build) must not download the
// whole module graph into a fresh, read-only module cache there.
func StateDir() (string, error) {
	if err := pinGoCaches(); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "syre-test-state-")
	if err != nil {
		return "", fmt.Errorf("create test state dir: %w", err)
	}
	return dir, nil
}

// FakeHome creates dir/home for tests that point HOME there. A go command run under it
// finds Go telemetry off: otherwise it writes counters into the fake home, and its
// detached telemetry child keeps writing there after the test binary removed dir.
func FakeHome(dir string) (string, error) {
	home := filepath.Join(dir, "home")
	cfg := filepath.Join(home, ".config") // os.UserConfigDir with XDG_CONFIG_HOME unset
	switch runtime.GOOS {
	case "darwin", "ios":
		cfg = filepath.Join(home, "Library", "Application Support")
	case "windows":
		// os.UserConfigDir is %AppData%, which a fake HOME does not move.
		cfg = ""
	}
	if cfg == "" {
		if err := os.MkdirAll(home, 0o755); err != nil {
			return "", fmt.Errorf("create test home: %w", err)
		}
		return home, nil
	}
	telemetry := filepath.Join(cfg, "go", "telemetry")
	if err := os.MkdirAll(telemetry, 0o755); err != nil {
		return "", fmt.Errorf("create test home: %w", err)
	}
	if err := os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off"), 0o644); err != nil {
		return "", fmt.Errorf("create test home: %w", err)
	}
	return home, nil
}

// pinGoCaches sets GOMODCACHE and GOCACHE to where the go command finds them for the
// real HOME. With no go command on PATH there is nothing to pin.
func pinGoCaches() error {
	if os.Getenv("GOMODCACHE") != "" && os.Getenv("GOCACHE") != "" {
		return nil
	}
	if _, err := exec.LookPath("go"); err != nil {
		return nil //nolint:nilerr // no go command: no test runs one, so no cache to pin
	}
	out, err := executil.Command("go", "env", "-json", "GOMODCACHE", "GOCACHE").Output()
	if err != nil {
		return fmt.Errorf("read go caches: %w", err)
	}
	var env struct{ GOMODCACHE, GOCACHE string }
	if err := json.Unmarshal(out, &env); err != nil {
		return fmt.Errorf("read go caches: %w", err)
	}
	for k, v := range map[string]string{"GOMODCACHE": env.GOMODCACHE, "GOCACHE": env.GOCACHE} {
		if v != "" {
			os.Setenv(k, v)
		}
	}
	return nil
}

// RemoveAll removes a test state directory, read-only entries included (a module
// cache, or a checkout's packed objects), which os.RemoveAll alone cannot empty.
func RemoveAll(dir string) {
	// A walk error only means fewer entries to make writable: os.RemoveAll reports
	// whatever then stays.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
		switch {
		case d == nil:
		case d.IsDir():
			_ = os.Chmod(path, 0o700)
		case d.Type().IsRegular():
			_ = os.Chmod(path, 0o600)
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, "remove test state dir:", err)
	}
}
