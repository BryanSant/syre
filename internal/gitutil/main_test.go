package gitutil

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain runs the package's tests against a git that reads none of the host's config.
// The host's system and global settings otherwise leak into every repository the tests
// make: Git for Windows ships core.autocrlf=true in its system config, which turns the
// files a test writes into CRLF on checkout, and a developer's global identity hides a
// test that commits without setting one (CI runners have none). Tests that need an
// identity set it on their own repository or with -c.
func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "gitutil-gitconfig-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitutil tests:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	global := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\tautocrlf = false\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "gitutil tests:", err)
		return 1
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": global, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintln(os.Stderr, "gitutil tests:", err)
			return 1
		}
	}
	return m.Run()
}
