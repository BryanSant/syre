package scratch

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// exitedPID is the id of a process that has exited.
func exitedPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func mkdirWithFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "left"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Own removes the directories of earlier runs whose process is gone (this process's own
// id included: a run before a reboot that reused it), keeps a live run's and anything
// that is no run's, and makes this run's directory the one temporary files go in until
// Release removes it.
func TestOwnSweepsOnlyDeadRunsOfItsParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "tmp", "m-1")
	dead := filepath.Join(parent, runPrefix+strconv.Itoa(exitedPID(t)))
	live := filepath.Join(parent, runPrefix+strconv.Itoa(os.Getppid()))
	stale := filepath.Join(parent, runPrefix+strconv.Itoa(os.Getpid()))
	other := filepath.Join(parent, "not-a-run")
	for _, d := range []string{dead, live, stale, other} {
		mkdirWithFile(t, d)
	}
	t.Cleanup(func() { _ = Release() })

	n, err := Own(parent)
	if err != nil || n != 2 {
		t.Fatalf("Own = (%d, %v), want (2, nil)", n, err)
	}
	for _, d := range []string{dead, filepath.Join(stale, "left")} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s survived the sweep (%v)", d, err)
		}
	}
	for _, d := range []string{live, other} {
		if _, err := os.Stat(filepath.Join(d, "left")); err != nil {
			t.Errorf("%s was swept: %v", d, err)
		}
	}
	if Dir() != stale {
		t.Fatalf("Dir() = %s, want this run's %s", Dir(), stale)
	}
	made, err := MkdirTemp("syre-acp-probe-x-")
	if err != nil {
		t.Fatal(err)
	}
	f, err := CreateTemp("syre-mcp-*.json")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	for _, p := range []string{made, f.Name()} {
		if filepath.Dir(p) != stale {
			t.Errorf("%s is not in this run's directory", p)
		}
	}

	if err := Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("this run's directory survived Release (%v)", err)
	}
	if d := Dir(); strings.HasPrefix(d, parent) {
		t.Fatalf("Dir() after Release = %s, still under the run's parent", d)
	}
	if runtime.GOOS != "windows" && Dir() != "/var/tmp" {
		if _, err := os.Stat("/var/tmp"); err == nil {
			t.Fatalf("Dir() without Own = %s, want /var/tmp", Dir())
		}
	}
}
