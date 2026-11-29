package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/syrehome"
)

// A service registered by an older `syred install` runs `syred run --config
// <old config dir>/syred.yaml`; after the migration moved it into the Syre home, run
// still finds it (SYR-EBTWV).
func TestRunConfigPathMovedIntoHome(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	t.Setenv("XDG_CONFIG_HOME", "")
	ucd, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(ucd, "syre")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "syred.yaml"), []byte("name: moved-box\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(user, ".syre")
	if rep := syrehome.Migrate(home, []string{old}, nil); len(rep.Moved) != 1 {
		t.Fatalf("migration: %+v", rep)
	}

	o := runOptions{configPath: filepath.Join(old, "syred.yaml")}
	cmd := newRunCmd()
	cfg, err := o.resolve(cmd.Flags())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "moved-box" || o.configPath != filepath.Join(home, "syred.yaml") {
		t.Fatalf("config %q, name %q", o.configPath, cfg.Name)
	}
}

// install with a non-default home keeps it on the service's command line.
func TestInstallKeepsNonDefaultHome(t *testing.T) {
	dev := t.TempDir()
	t.Setenv(syrehome.StateDirEnv, "")
	t.Setenv(syrehome.Env, dev)
	_, extra, err := buildInstallConfig(parseInstall(t, "--name", "box"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(extra, " "); got != "--home "+dev {
		t.Fatalf("extra args %q", got)
	}
	// A development hub (SYRE_HOME=<dev>) that keeps this machine's syred in the
	// default home (SYRE_STATE_DIR=~/.syre) installs it there, without --home.
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	t.Setenv(syrehome.StateDirEnv, filepath.Join(user, ".syre"))
	if _, extra, _ := buildInstallConfig(parseInstall(t, "--name", "box")); len(extra) != 0 {
		t.Fatalf("dev hub, default syred state: extra args %q", extra)
	}
	t.Setenv(syrehome.StateDirEnv, "")
	t.Setenv(syrehome.Env, "")
	if _, extra, _ := buildInstallConfig(parseInstall(t, "--name", "box")); len(extra) != 0 {
		t.Fatalf("default home: extra args %q", extra)
	}
}
