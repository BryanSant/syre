//go:build windows || linux

package setup

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
)

// prevBuildSleeperEnv makes the test binary run until killed.
const prevBuildSleeperEnv = "SYRE_SETUP_TEST_SLEEP"

func TestMain(m *testing.M) {
	if os.Getenv(prevBuildSleeperEnv) != "" {
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A process started from a binary that setup then replaces is reported as running a
// previous build, with its pid; once it has ended, nothing is.
func TestPreviousBuildProcessesFindsAReplacedBinary(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "syre"+filepath.Ext(self))
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(exe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	_ = src.Close()
	_ = dst.Close()
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), prevBuildSleeperEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	end := func() {
		if !ended {
			ended = true
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(end)
	if got := PreviousBuildProcesses([]string{exe}); len(got) != 0 {
		t.Fatalf("before the replace: %v", got)
	}
	next := filepath.Join(dir, "next")
	if err := os.WriteFile(next, []byte("the new build"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.ReplaceExecutable(next, exe); err != nil {
		t.Fatal(err)
	}
	got := PreviousBuildProcesses([]string{exe})
	pid := fmt.Sprintf("pid %d", cmd.Process.Pid)
	if len(got) != 1 || !strings.Contains(got[0], pid) {
		t.Fatalf("after the replace: %q, want one line with %s", got, pid)
	}
	t.Logf("reported: %s", got[0])
	end()
	if got := PreviousBuildProcesses([]string{exe}); len(got) != 0 {
		t.Fatalf("after it ended: %v", got)
	}
}
