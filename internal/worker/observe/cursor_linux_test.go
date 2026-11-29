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

// The non-dumpable case end to end, against a fake /proc: cursor-agent's top process is
// named MainThread, its cwd and fd can't be read, and its chat still goes alive, then
// done the discovery after it exits (SYR-GWCQM).
func TestCursorDiscoverWithANonDumpableProcess(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	work := t.TempDir()
	boot := time.Now().Add(-1000 * time.Second).Truncate(time.Second)
	writeFile(t, filepath.Join(root, "stat"), fmt.Sprintf("cpu 0 0 0 0\nbtime %d\n", boot.Unix()), time.Time{})
	started := time.Now().Add(-time.Minute)
	ticks := int64(started.Sub(boot) / (time.Second / 100))
	fakeProc(t, root, 1, 0, "systemd", "S", 1, []string{"/sbin/init"}, "/")
	fakeProc(t, root, 400, 1, "zsh", "S", ticks-100, []string{"-zsh"}, work)
	agent := []string{"/u/.local/bin/cursor-agent", "--disable-sigusr1", "--use-system-ca", "/u/.local/share/cursor-agent/versions/2026.11.22-e9042b2/index.js", "--model", "composer-2.5"}
	fakeProc(t, root, 500, 400, "MainThread", "S", ticks, agent, "")
	fakeProc(t, root, 510, 500, "MainThread", "S", ticks+50, []string{"/u/.local/share/cursor-agent/versions/2026.11.22-e9042b2/node", "/u/.local/share/cursor-agent/versions/2026.11.22-e9042b2/index.js", "worker-server"}, "")
	cursorChatAt(t, home, "earlier", work, started.Add(-time.Hour), started.Add(-time.Hour))
	cursorChatAt(t, home, "c1", work, started.Add(15*time.Second), time.Now())

	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
	// The worker's readers (openfiles_linux.go, resolveProcessCwd) against the fake root.
	openFiles := func(pid int) []string {
		dir := filepath.Join(root, strconv.Itoa(pid), "fd")
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		var out []string
		for _, e := range ents {
			if target, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil && filepath.IsAbs(target) {
				out = append(out, target)
			}
		}
		return out
	}
	cwd := func(pid int) string {
		p, _ := os.Readlink(filepath.Join(root, strconv.Itoa(pid), "cwd"))
		return p
	}
	src := &CursorSource{Dirs: func() []CursorDir { return []CursorDir{{Dir: home}} },
		Procs: shells.ProcSourceAt(root), OpenFiles: openFiles, Cwd: cwd}
	since := time.Now().Add(-10 * time.Minute)
	got, err := src.Discover(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	if a := cursorAliveByID(got); len(a) != 1 || a["c1"] != 500 {
		t.Fatalf("live: %v %+v", a, got)
	}
	if got[0].Ancestors[0] != 400 {
		t.Fatalf("ancestors: %v", got[0].Ancestors)
	}
	// It exits; its shell hasn't reaped it yet (a zombie). The process list is still
	// cached (10 s), but the exit is seen at once.
	fakeProc(t, root, 500, 400, "MainThread", "Z", ticks, nil, "")
	got, _ = src.Discover(context.Background(), since)
	if a := cursorAliveByID(got); len(a) != 1 || a["c1"] != 0 {
		t.Fatalf("after exit: %v", a)
	}
	// Reaped, and its worker-server left behind in the chat's cwd: still done, then gone.
	if err := os.RemoveAll(filepath.Join(root, "500")); err != nil {
		t.Fatal(err)
	}
	fakeProc(t, root, 510, 1, "MainThread", "S", ticks+50, []string{"/u/.local/share/cursor-agent/versions/2026.11.22-e9042b2/node", "/u/.local/share/cursor-agent/versions/2026.11.22-e9042b2/index.js", "worker-server"}, "")
	got, _ = src.Discover(context.Background(), since)
	if a := cursorAliveByID(got); a["c1"] == 500 {
		t.Fatalf("after reap: %v", a)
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
