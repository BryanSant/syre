//go:build windows

package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A process whose working directory is a directory keeps Windows from deleting it, and
// the Restart Manager does not report it: FileHolders reads each process's current
// directory, a 64-bit one's and a 32-bit (WOW64) one's.
func TestFileHoldersNamesAWorkingDirectory(t *testing.T) {
	root := os.Getenv("SystemRoot")
	for name, exe := range map[string]string{
		"native": filepath.Join(root, "System32", "cmd.exe"),
		"wow64":  filepath.Join(root, "SysWOW64", "cmd.exe"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := os.Stat(exe); err != nil {
				t.Skipf("no %s", exe)
			}
			dir := filepath.Join(t.TempDir(), "held")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// cmd waits on its stdin, in dir, until the pipe closes.
			cmd := exec.Command(exe, "/q", "/k")
			cmd.Dir = dir
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = stdin.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			})
			var found *Holder
			for deadline := time.Now().Add(5 * time.Second); found == nil && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				for _, h := range FileHolders(dir) {
					if h.PID == cmd.Process.Pid {
						found = &h
					}
				}
			}
			if found == nil {
				t.Fatalf("pid %d (working directory %s) not found", cmd.Process.Pid, dir)
			}
			if !found.Cwd || !strings.EqualFold(found.Name, "cmd.exe") {
				t.Fatalf("holder %+v", *found)
			}
			if err := os.Remove(dir); err == nil {
				t.Fatal("Windows deleted a directory a process works in; the premise of this test is gone")
			}
			if hs := FileHolders(filepath.Join(dir, "..", "other")); len(hs) != 0 {
				t.Fatalf("holders of an unrelated path: %v", hs)
			}
		})
	}
}
