package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/syrehome"
)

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
