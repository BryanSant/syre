package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkerConfigInheritShellEnv(t *testing.T) {
	// Zero value defaults to true.
	var zero WorkerConfig
	if !zero.ShouldInheritShellEnv() {
		t.Fatal("default ShouldInheritShellEnv() = false, want true")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "syred.toml")
	if err := os.WriteFile(path, []byte("inherit_shell_env = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWorkerConfig(path)
	if err != nil {
		t.Fatalf("LoadWorkerConfig: %v", err)
	}
	if cfg.ShouldInheritShellEnv() {
		t.Fatal("ShouldInheritShellEnv() = true after inherit_shell_env = false")
	}
}
