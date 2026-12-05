package running

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

// The system's process list gives the creation time GetProcessTimes gives (a process
// this one may not open is told apart from a pid's later owner the same way), and does
// not list an exited process, even while a handle keeps its process object alive.
func TestListedProcessStartMatchesProcessStart(t *testing.T) {
	want, err := ProcessStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := listedProcessStart(os.Getpid()); err != nil || got != want {
		t.Fatalf("listed %q, %v; want %q", got, err, want)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got, err := listedProcessStart(cmd.Process.Pid); err == nil {
		t.Fatalf("an exited process is listed: %q", got)
	}
}
