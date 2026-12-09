// Package testenv isolates a test binary from the developer's machine: the TestMain of
// a package whose tests start hubs or daemons calls Main.
package testenv

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/secrets"
)

// Main runs m with its state, config, credentials, work roots and secret key in a fresh
// temporary directory, so hubs and daemons the tests start never write into the source
// tree or the developer's ~/.syre, never read the developer's CLI credentials, and never
// find (and install, restarting it) the developer's real syred. It returns m's exit code.
func Main(m *testing.M) int {
	dir, err := os.MkdirTemp("", "syre-test-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test state dir:", err)
		return 1
	}
	defer os.RemoveAll(dir)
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
