package syrehome

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func clearEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, k := range []string{Env, ConfigDirEnv, StateDirEnv} {
		t.Setenv(k, "")
	}
	return home
}

func TestHomeDefault(t *testing.T) {
	home := clearEnv(t)
	want := filepath.Join(home, ".syre")
	if h, err := Home(); err != nil || h != want {
		t.Fatalf("Home() = %q, %v; want %q", h, err, want)
	}
	if c, _ := ConfigDir(); c != want {
		t.Fatalf("ConfigDir() = %q", c)
	}
	if s := StateDir(); s != want {
		t.Fatalf("StateDir() = %q", s)
	}
	if Overridden() {
		t.Fatal("default home reported as overridden")
	}
	if a := HomeArgs(StateDir()); a != nil {
		t.Fatalf("HomeArgs() = %q, want none for the default", a)
	}
}

func TestHomeEnv(t *testing.T) {
	clearEnv(t)
	dev := t.TempDir()
	t.Setenv(Env, dev)
	if h, _ := Home(); h != dev {
		t.Fatalf("Home() = %q, want %q", h, dev)
	}
	if c, _ := ConfigDir(); c != dev {
		t.Fatalf("ConfigDir() = %q", c)
	}
	if s := StateDir(); s != dev {
		t.Fatalf("StateDir() = %q", s)
	}
	if !Overridden() {
		t.Fatal("not overridden")
	}
	if a := HomeArgs(StateDir()); !slices.Equal(a, []string{"--home", dev}) {
		t.Fatalf("HomeArgs() = %q", a)
	}
	// The narrower overrides win for their side.
	cfg, st := t.TempDir(), t.TempDir()
	t.Setenv(ConfigDirEnv, cfg)
	t.Setenv(StateDirEnv, st)
	if c, _ := ConfigDir(); c != cfg {
		t.Fatalf("ConfigDir() = %q", c)
	}
	if s := StateDir(); s != st {
		t.Fatalf("StateDir() = %q", s)
	}
}

func TestHomeFlagRelative(t *testing.T) {
	clearEnv(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	abs, rel, err := Set("dev-home")
	if err != nil || !rel || abs != filepath.Join(cwd, "dev-home") {
		t.Fatalf("Set = %q %v %v", abs, rel, err)
	}
	if os.Getenv(Env) != abs {
		t.Fatalf("$%s = %q, want the absolute path", Env, os.Getenv(Env))
	}
	// Moving away later does not move the home.
	t.Chdir(t.TempDir())
	if h, _ := Home(); h != abs {
		t.Fatalf("Home() = %q after chdir", h)
	}
	if _, _, err := Set(" "); err == nil {
		t.Fatal("empty --home accepted")
	}
}

func TestNormalizeEnv(t *testing.T) {
	clearEnv(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv(StateDirEnv, "state")
	notes := NormalizeEnv()
	if os.Getenv(StateDirEnv) != filepath.Join(cwd, "state") || len(notes) != 1 || !strings.Contains(notes[0], "relative") {
		t.Fatalf("$%s = %q, notes %q", StateDirEnv, os.Getenv(StateDirEnv), notes)
	}
}

// A hub's own home never reaches the syred it manages (SYR-9CXHJ); only the explicit
// syred home does, and $SYRE_STATE_DIR (syred's own narrowing) passes through.
func TestSyredEnv(t *testing.T) {
	environ := []string{"PATH=/bin", "SYRE_HOME=/dev/hub", "SYRE_CONFIG_DIR=/dev/cfg", "SYRED_HOME=/dev/syred", "SYRE_STATE_DIR=/st", "SYRE_INSTALL_DRY_RUN=1"}
	got := SyredEnv(environ, "")
	want := []string{"PATH=/bin", "SYRE_STATE_DIR=/st", "SYRE_INSTALL_DRY_RUN=1"}
	if !slices.Equal(got, want) {
		t.Fatalf("SyredEnv = %q, want %q", got, want)
	}
	got = SyredEnv(environ, "/dev/syred")
	if !slices.Equal(got, append(want, "SYRE_HOME=/dev/syred")) {
		t.Fatalf("SyredEnv with a syred home = %q", got)
	}
}

func TestSyredStateDir(t *testing.T) {
	home := clearEnv(t)
	t.Setenv(Env, filepath.Join(home, "devhub"))
	if got := SyredStateDir(""); got != filepath.Join(home, ".syre") {
		t.Fatalf("SyredStateDir() = %q, want the default home, not the hub's", got)
	}
	knob := filepath.Join(home, "syred-dev")
	if got := SyredStateDir(knob); got != knob {
		t.Fatalf("SyredStateDir(knob) = %q", got)
	}
	st := filepath.Join(home, "state")
	t.Setenv(StateDirEnv, st)
	if got := SyredStateDir(knob); got != st {
		t.Fatalf("SyredStateDir with $%s = %q", StateDirEnv, got)
	}
}
