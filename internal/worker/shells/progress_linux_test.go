//go:build linux

package shells

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// startTree runs `sh -c '<script>; true'` under a `sh -c '…; true'` stand-in for the
// agent (the trailing true keeps sh from exec'ing the last command). It runs in its own
// process group, killed at cleanup.
func startTree(t *testing.T, script string) int {
	t.Helper()
	c := exec.Command("sh", "-c", "sh -c '"+script+"; true'; true")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatalf("start %q: %v", script, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		_ = c.Wait()
	})
	return c.Process.Pid
}

// TestProgressOnLinux: a loop reading a file with a shell builtin shows I/O (rchar); a
// sleep shows neither CPU nor I/O.
func TestProgressOnLinux(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes for several seconds")
	}
	polling := startTree(t, "while :; do read l < /proc/self/stat; sleep 1; done")
	inert := startTree(t, "sleep 60")
	roots := map[string]int{"task:polling": polling, "task:inert": inert}
	time.Sleep(500 * time.Millisecond)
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
	if sh := p.Shells[0]; !sh.IOKnown || !sh.CPUKnown || sh.IOAt.Before(start) {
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

func TestParseIO(t *testing.T) {
	raw := []byte("rchar: 1200\nwchar: 34\nsyscr: 5\nsyscw: 2\nread_bytes: 0\nwrite_bytes: 0\ncancelled_write_bytes: 0\n")
	if n, ok := parseIO(raw); !ok || n != 1234 {
		t.Fatalf("parseIO = %d, %v", n, ok)
	}
	if _, ok := parseIO([]byte("rchar: 1\n")); ok {
		t.Fatal("a partial file parsed")
	}
	p := Proc{PID: os.Getpid()}
	OSSource().Details(&p)
	if !p.IOKnown || p.IO == 0 {
		t.Fatalf("own process I/O not read: %+v", p)
	}
}
