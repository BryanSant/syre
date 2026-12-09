//go:build windows

package proctree

import (
	"errors"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/procs"
)

// A process whose parent exited keeps that parent's PID; when one of the session's
// processes later gets that PID, the older process is not part of the session's tree,
// so Suspend never freezes it.
func TestTreeSkipsAParentPIDReusedByALaterProcess(t *testing.T) {
	old := readTable
	t.Cleanup(func() { readTable = old })
	readTable = func() ([]procs.Proc, error) {
		return []procs.Proc{
			{PID: 500, PPID: 4, Start: time.Unix(2000, 0)},
			{PID: 501, PPID: 500, Start: time.Unix(2001, 0)},
			{PID: 502, PPID: 501, Start: time.Unix(2002, 0)},
			{PID: 900, PPID: 501, Start: time.Unix(1000, 0)}, // its parent was an earlier 501
		}, nil
	}
	got, err := tree(500)
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint32{500, 501, 502}; !slices.Equal(got, want) {
		t.Fatalf("tree = %v, want %v", got, want)
	}
	if _, err := tree(77); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("tree of a missing root: %v", err)
	}
}

// startTicker runs cmd.exe, which starts a PowerShell child that writes an increasing
// counter to path: suspension must reach the descendant.
//
// The child opens the file once and overwrites a fixed-width number in place. Rewriting
// the file with WriteAllText every tick reopened and truncated it each time, which lets a
// virus scanner or the test's own reader hold it open (a sharing violation skips the
// tick) and lets a read land on the empty file between the truncate and the write.
func startTicker(t *testing.T, path string) (int, func()) {
	t.Helper()
	script := `$f=[IO.File]::Open('` + path + `','OpenOrCreate','Write','ReadWrite'); $i=0; ` +
		`while ($true) { $i++; $b=[Text.Encoding]::ASCII.GetBytes($i.ToString('D12')); ` +
		`$f.Position=0; $f.Write($b,0,$b.Length); $f.Flush(); Start-Sleep -Milliseconds 50 }`
	cmd := exec.Command("cmd.exe", "/c", "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	return pid, func() {
		_ = Resume(pid)
		kill := exec.Command("taskkill", "/F", "/T", "/PID", itoa(pid))
		_ = kill.Run()
		_ = cmd.Wait()
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
