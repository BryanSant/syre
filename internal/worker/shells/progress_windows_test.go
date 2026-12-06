//go:build windows

package shells

import (
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// startTree runs `cmd /c cmd /c <argv>`: the outer cmd stands in for the agent (the
// session's root), the inner cmd is the shell the tracker counts.
func startTree(t *testing.T, argv ...string) int {
	t.Helper()
	c := exec.Command("cmd", append([]string{"/c", "cmd", "/c"}, argv...)...)
	if err := c.Start(); err != nil {
		t.Fatalf("start %v: %v", argv, err)
	}
	t.Cleanup(func() {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid)).Run()
		_ = c.Wait()
	})
	return c.Process.Pid
}

// TestProgressOnWindows: a command printing every second (ping) shows I/O; one waiting
// on a signal that never comes (waitfor) shows neither CPU nor I/O. Both look "busy"
// to the shell count (a child process runs).
func TestProgressOnWindows(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes for several seconds")
	}
	polling := startTree(t, "ping", "-n", "60", "127.0.0.1")
	inert := startTree(t, "waitfor", "/t", "60", "SyreNeverSignal")
	roots := map[string]int{"task:polling": polling, "task:inert": inert}
	time.Sleep(1500 * time.Millisecond) // past start-up work
	tr := New(Options{})
	tr.Tick(roots) // baseline
	start := time.Now()
	for range 4 {
		time.Sleep(time.Second)
		tr.Tick(roots)
	}
	p, ok := tr.Progress("task:polling")
	if !ok || len(p.Shells) != 1 {
		t.Fatalf("polling: %+v (%v)", p, ok)
	}
	if sh := p.Shells[0]; !sh.IOKnown || !sh.CPUKnown || sh.IOAt.Before(start) || !sh.Busy {
		t.Fatalf("polling shell shows no I/O: %+v", sh)
	}
	p, ok = tr.Progress("task:inert")
	if !ok || len(p.Shells) != 1 {
		t.Fatalf("inert: %+v (%v)", p, ok)
	}
	if sh := p.Shells[0]; !sh.IOKnown || !sh.CPUKnown || !sh.IOAt.IsZero() || !sh.CPUAt.IsZero() || !sh.Busy {
		t.Fatalf("inert shell shows activity: %+v", sh)
	}
}
