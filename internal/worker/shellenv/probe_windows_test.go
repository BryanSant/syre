//go:build windows

package shellenv

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestMergeWindowsRegistryEnv(t *testing.T) {
	base := []string{
		"SystemRoot=C:\\WINDOWS",
		"USERPROFILE=C:\\Users\\alice",
		"USERNAME=alice",
	}
	// As on a real machine, HKLM holds SYSTEM's own USERNAME and TEMP.
	machine := []regEnvVal{
		{name: "Path", value: `%SystemRoot%\system32;C:\Program Files\Git\cmd`, expand: true},
		{name: "SHARED", value: "from-machine"},
		{name: "MACHINE_ONLY", value: "yes"},
		{name: "USERNAME", value: "SYSTEM"},
		{name: "TEMP", value: `%SystemRoot%\TEMP`, expand: true},
	}
	user := []regEnvVal{
		{name: "PATH", value: `%GOPATH%\bin;%USERPROFILE%\.local\bin`, expand: true},
		{name: "GOPATH", value: `%USERPROFILE%\go`, expand: true},
		{name: "SHARED", value: "from-user"},
		{name: "UNKNOWN_REF", value: `%DOES_NOT_EXIST%\bin`, expand: true},
		{name: "TEMP", value: `%USERPROFILE%\AppData\Local\Temp`, expand: true},
	}

	got := mergeWindowsRegistryEnv(machine, user, base)

	if v, ok := got["USERNAME"]; ok {
		t.Errorf("USERNAME = %q: the machine key's value must not reach the overlay", v)
	}
	if v := LookupEnv(Merge(base, got), "USERNAME"); v != "alice" {
		t.Errorf("merged USERNAME = %q, want alice", v)
	}
	if got["TEMP"] != `C:\Users\alice\AppData\Local\Temp` {
		t.Errorf("TEMP = %q, want the user's", got["TEMP"])
	}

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
	if me := os.Getenv("USERNAME"); me != "" && !strings.EqualFold(me, "SYSTEM") {
		if v := LookupEnv(Merge(os.Environ(), env), "USERNAME"); v != me {
			t.Errorf("merged USERNAME = %q, want %q", v, me)
		}
	}
}
