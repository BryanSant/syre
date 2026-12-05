//go:build !windows

package syrehome

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeDirIsPerUserInTmp(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()) // not used: a service and an SSH session differ
	if got, want := RuntimeDir(), "/tmp/syre-"+strconv.Itoa(os.Getuid()); got != want {
		t.Fatalf("RuntimeDir() = %q, want %q", got, want)
	}
}

func TestEnsureRuntimeDirMakesItPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rt")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckRuntimeDir(dir); err == nil || !strings.Contains(err.Error(), "others can open it") {
		t.Fatalf("a 0755 directory must be refused to a dialer: %v", err)
	}
	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %o, want 700", fi.Mode().Perm())
	}
	if err := CheckRuntimeDir(dir); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(t.TempDir(), "new")
	if err := EnsureRuntimeDir(fresh); err != nil {
		t.Fatal(err)
	}
	if err := CheckRuntimeDir(fresh); err != nil {
		t.Fatal(err)
	}
}

// A symlink in /tmp may point anywhere another user chose: never listen or dial
// through one.
func TestRuntimeDirRefusesSymlink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "rt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(string) error{"Ensure": EnsureRuntimeDir, "Check": CheckRuntimeDir} {
		if err := f(link); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("%s: a symlink must be refused: %v", name, err)
		}
	}
}
