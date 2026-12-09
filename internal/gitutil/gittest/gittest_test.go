package gittest_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/gitutil/gittest"
)

// The host's global config and identity variables do not reach a test's git.
func TestRunIgnoresTheHostsConfig(t *testing.T) {
	host := filepath.Join(t.TempDir(), "host-gitconfig")
	if err := os.WriteFile(host, []byte("[user]\n\tname = Host\n[core]\n\tautocrlf = true\n[init]\n\tdefaultBranch = trunk\n[credential]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", host)
	t.Setenv("GIT_AUTHOR_NAME", "Host")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "elsewhere"))

	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	if got := gittest.Run(t, dir, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("default branch %q", got)
	}
	if got, _ := gittest.Try(t, dir, "config", "core.autocrlf"); got != "false" {
		t.Fatalf("core.autocrlf %q", got)
	}
	if got, _ := gittest.Try(t, dir, "config", "credential.helper"); got != "" {
		t.Fatalf("credential.helper %q", got)
	}
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	if got := gittest.Run(t, dir, "log", "-1", "--format=%an <%ae>"); got != "T <t@example.com>" {
		t.Fatalf("author %q", got)
	}
	// The repository's own config still applies.
	gittest.Run(t, dir, "config", "user.name", "Local")
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	if got := gittest.Run(t, dir, "log", "-1", "--format=%an"); got != "Local" {
		t.Fatalf("local identity %q", got)
	}
}
