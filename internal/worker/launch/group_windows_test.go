//go:build windows

package launch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const helperEnv = "SYRE_LAUNCH_TEST_HELPER"

// TestMain lets the test binary stand in for a script (leader) and the long-running
// process it starts (child).
func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "leader":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), helperEnv+"=child")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		_ = os.WriteFile(os.Getenv("SYRE_LAUNCH_TEST_PIDFILE"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		time.Sleep(time.Minute)
		os.Exit(0)
	case "child":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// A command stopped by its context the way syred stops a prepare script (the soft stage
// as Cancel, a WaitDelay, then the hard stage) takes the processes it started with it.
func TestKillGroupStopsTheTreeOnTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"=leader", "SYRE_LAUNCH_TEST_PIDFILE="+pidFile)
	SetGroup(cmd)
	cmd.Cancel = func() error {
		KillGroup(cmd, false)
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var child int
	for deadline := time.Now().Add(20 * time.Second); child == 0; {
		if raw, err := os.ReadFile(pidFile); err == nil && len(raw) > 0 {
			child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		} else if time.Now().After(deadline) {
			t.Fatal("the leader never started its child")
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(child); err == nil {
			_ = p.Kill()
		}
	})
	cancel()
	_ = cmd.Wait()
	KillGroup(cmd, true)
	for deadline := time.Now().Add(5 * time.Second); alive(child); {
		if time.Now().After(deadline) {
			t.Fatalf("child %d survived its group being stopped", child)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
