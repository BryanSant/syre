//go:build windows

package atomicfile

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// copyFile copies the test binary to path.
func copyFile(t *testing.T, from, path string) {
	t.Helper()
	src, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
}

// startFrom runs a copy of the test binary from path, so its image is in use until it
// is ended.
func startFrom(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(path, "-test.run=^$")
	cmd.Env = append(os.Environ(), sleeperEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// The incident of a real upgrade: syre.exe runs (the hub), and syre.exe.old runs too (a
// desktop app window started two installs ago). The replace moves the running file
// aside to a name of its own and succeeds; once the processes have ended, a sweep
// removes both aside files.
func TestReplaceARunningExeWhileAnOlderAsideRuns(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	to := filepath.Join(dir, "syre.exe")
	copyFile(t, self, to+".old-0a1b2c3d4e5f")
	copyFile(t, self, to)
	older := startFrom(t, to+".old-0a1b2c3d4e5f")
	current := startFrom(t, to)
	// Both images are in use: neither can be removed or overwritten.
	if err := os.Remove(to + ".old-0a1b2c3d4e5f"); err == nil {
		t.Fatal("removed a running image: the test does not model the lock")
	}
	from := filepath.Join(dir, "next.exe")
	if err := os.WriteFile(from, []byte("the new build"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceExecutable(from, to); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if got, _ := os.ReadFile(to); string(got) != "the new build" {
		t.Fatalf("%s holds %q", to, got)
	}
	aside := AsideFiles(to)
	if len(aside) != 2 {
		t.Fatalf("aside files %v, want the two running images", aside)
	}
	// A sweep while they run removes nothing.
	if removed := SweepAside(to); len(removed) != 0 {
		t.Fatalf("swept running images %v", removed)
	}
	for _, c := range []*exec.Cmd{older, current} {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
	if removed := SweepAside(to); len(removed) != 2 {
		t.Fatalf("swept %v, want %v", removed, aside)
	}
	if left := AsideFiles(to); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// A file that can be neither overwritten nor moved aside (another process holds it open
// without delete sharing) fails the replace with an error that names it, and leaves it
// and nothing else behind.
func TestReplaceNamesTheFileInTheWay(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "syre.exe")
	if err := os.WriteFile(to, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(to) // Go opens without FILE_SHARE_DELETE: no rename, no delete
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	from := filepath.Join(dir, "next.exe")
	if err := os.WriteFile(from, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = ReplaceExecutable(from, to)
	if err == nil || !strings.Contains(err.Error(), "a process holds "+to+" open") {
		t.Fatalf("replace: %v", err)
	}
	if got, _ := os.ReadFile(to); string(got) != "v1" {
		t.Fatalf("%s holds %q", to, got)
	}
	if left := AsideFiles(to); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}
