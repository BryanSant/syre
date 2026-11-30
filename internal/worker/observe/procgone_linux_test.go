//go:build linux

package observe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/shells"
)

// fakeProc lays out /proc/<pid> the way Linux shows it to the process's own user:
// stat and cmdline always; cwd and fd only when the process is dumpable.
func fakeProc(t *testing.T, root string, pid, ppid int, comm, state string, startTicks int64, argv []string, cwd string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// pid (comm) state ppid pgrp session tty tpgid flags minflt cminflt majflt cmajflt
	// utime stime cutime cstime priority nice num_threads itrealvalue starttime …
	stat := fmt.Sprintf("%d (%s) %s %d %d %d 34816 %d 4194304 0 0 0 0 5 2 0 0 20 0 12 0 %d 0 0\n",
		pid, comm, state, ppid, pid, pid, pid, startTicks)
	writeFile(t, filepath.Join(dir, "stat"), stat, time.Time{})
	writeFile(t, filepath.Join(dir, "cmdline"), strings.Join(argv, "\x00")+"\x00", time.Time{})
	if cwd != "" {
		_ = os.Symlink(cwd, filepath.Join(dir, "cwd"))
		_ = os.MkdirAll(filepath.Join(dir, "fd"), 0o755)
		_ = os.Symlink("/dev/pts/3", filepath.Join(dir, "fd", "0"))
	}
}

func TestProcGone(t *testing.T) {
	root := t.TempDir()
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	fakeProc(t, root, 7, 1, "MainThread", "S", 1, []string{"x"}, "")
	fakeProc(t, root, 8, 1, "a) b", "Z", 1, []string{"x"}, "")
	if procGone(7) || !procGone(8) || !procGone(9) {
		t.Fatalf("7 %v, 8 %v, 9 %v", procGone(7), procGone(8), procGone(9))
	}
}
