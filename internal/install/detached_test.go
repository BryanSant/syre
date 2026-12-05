package install

import (
	"path/filepath"
	"testing"
)

func TestRunsConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "syred-nohup-box.toml")
	for _, args := range [][]string{{"run", "-c", cfg}, {"run", "--config", cfg}, {"run", "--config=" + cfg}} {
		if !runsConfig(args, cfg) {
			t.Errorf("%q does not run %s", args, cfg)
		}
	}
	if runsConfig([]string{"run", "-c", cfg + ".other"}, cfg) || runsConfig([]string{"run"}, cfg) || runsConfig([]string{"run", "-c"}, cfg) {
		t.Error("another command line runs the config")
	}
	if !IsNohupConfig(cfg) || IsNohupConfig(filepath.Join(filepath.Dir(cfg), "syred.toml")) {
		t.Error("IsNohupConfig")
	}
}
