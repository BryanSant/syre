//go:build windows

package shellenv

import (
	"context"
	"strings"
	"testing"
)

func TestMergeWindowsRegistryEnv(t *testing.T) {
	base := []string{
		"SystemRoot=C:\\WINDOWS",
		"USERPROFILE=C:\\Users\\alice",
	}
	machine := []regEnvVal{
		{name: "Path", value: `%SystemRoot%\system32;C:\Program Files\Git\cmd`, expand: true},
		{name: "SHARED", value: "from-machine"},
		{name: "MACHINE_ONLY", value: "yes"},
	}
	user := []regEnvVal{
		{name: "PATH", value: `%GOPATH%\bin;%USERPROFILE%\.local\bin`, expand: true},
		{name: "GOPATH", value: `%USERPROFILE%\go`, expand: true},
		{name: "SHARED", value: "from-user"},
		{name: "UNKNOWN_REF", value: `%DOES_NOT_EXIST%\bin`, expand: true},
	}

	got := mergeWindowsRegistryEnv(machine, user, base)

	wantPath := `C:\WINDOWS\system32;C:\Program Files\Git\cmd;C:\Users\alice\go\bin;C:\Users\alice\.local\bin`
	if got["PATH"] != wantPath {
		t.Errorf("PATH = %q, want %q", got["PATH"], wantPath)
	}
	if got["GOPATH"] != `C:\Users\alice\go` {
		t.Errorf("GOPATH = %q", got["GOPATH"])
	}
	if got["SHARED"] != "from-user" {
		t.Errorf("SHARED = %q, want from-user", got["SHARED"])
	}
	if got["MACHINE_ONLY"] != "yes" {
		t.Errorf("MACHINE_ONLY = %q", got["MACHINE_ONLY"])
	}
	if got["UNKNOWN_REF"] != `%DOES_NOT_EXIST%\bin` {
		t.Errorf("UNKNOWN_REF = %q", got["UNKNOWN_REF"])
	}
}

func TestProbeWindowsLive(t *testing.T) {
	env, source, err := defaultProbe(context.Background())
	if err != nil {
		t.Fatalf("defaultProbe: %v", err)
	}
	if source != "registry" {
		t.Errorf("source = %q, want registry", source)
	}
	if !strings.Contains(strings.ToLower(env["PATH"]), "system32") {
		t.Errorf("expected System32 in Windows registry PATH, got %q", env["PATH"])
	}
}
