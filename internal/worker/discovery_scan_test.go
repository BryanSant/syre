package worker

import (
	"context"
	"runtime"

	"testing"
	"time"

	"github.com/BryanSant/syre/internal/worker/observe"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// fakeTable is a process table whose CPU times the test advances.
type fakeTable struct {
	procs []shells.Proc
	argv  map[int][]string
}

func (f *fakeTable) Snapshot() ([]shells.Proc, error) {
	return append([]shells.Proc(nil), f.procs...), nil
}
func (f *fakeTable) Details(*shells.Proc)  {}
func (f *fakeTable) Argv(pid int) []string { return f.argv[pid] }

func TestPassiveScanReadsTheProcessTable(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	stubCwd(disc, func(context.Context, int) string { return "/repo" })
	start := time.Now().Add(-time.Hour)
	tbl := &fakeTable{
		procs: []shells.Proc{
			{PID: 100, PPID: 1, Name: "node", Start: start, CPU: time.Second, CPUKnown: true},
			{PID: 200, PPID: 1, Name: "bash"},
		},
		argv: map[int][]string{100: {"node", "/usr/lib/node_modules/@github/copilot/index.js"}},
	}
	disc.procs = tbl
	disc.ScanPassiveProcesses(context.Background())
	got := log.all()
	if len(got) != 1 || got[0].Agent != "copilot" || got[0].Status != "idle" || got[0].Cwd != "/repo" {
		t.Fatalf("first scan: %+v", got)
	}
	// Busy since the last scan (CPU time grew a lot): working.
	tbl.procs[0].CPU += 10 * time.Second
	time.Sleep(20 * time.Millisecond)
	disc.ScanPassiveProcesses(context.Background())
	if got := log.all(); len(got) != 2 || got[1].Status != "working" {
		t.Fatalf("busy scan: %+v", got)
	}
	// Exited: done.
	tbl.procs = tbl.procs[1:]
	disc.ScanPassiveProcesses(context.Background())
	if got := log.all(); len(got) != 3 || got[2].Status != "done" {
		t.Fatalf("exit: %+v", got)
	}
}

func TestPassiveScanLeavesSourcedAgentsToTheirRecords(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	stubCwd(disc, func(context.Context, int) string { return "/repo" })
	disc.observed = newObservedSessions(observedConfig{
		ClaudeDirs: func() []observe.ClaudeDir { return []observe.ClaudeDir{{Dir: t.TempDir()}} },
		Procs:      osProcTable(),
	}, disc.emitIfChanged)
	// A busy claude is not guessed "working" from CPU: claude's own records say.
	disc.scanProcessList(context.Background(), []psEntry{
		{pid: 300, ppid: 1, comm: "claude", pcpu: 90},
		{pid: 400, ppid: 1, comm: "codex", pcpu: 90},
	})
	got := log.all()
	if len(got) != 1 || got[0].Agent != "codex" || got[0].Status != "working" {
		t.Fatalf("got %+v", got)
	}
}

func TestPassiveScanIgnoresCodexAppServerDaemon(t *testing.T) {
	var log emitLog
	disc := NewSessionDiscovery(t.TempDir(), nil, log.emit)
	stubCwd(disc, func(context.Context, int) string { return `C:\Users\u\.codex\app-server-daemon\workdir` })
	bin := "codex"
	if runtime.GOOS == "windows" {
		bin = "codex.exe"
	}
	disc.procs = &fakeTable{
		procs: []shells.Proc{
			{PID: 17120, PPID: 1, Name: bin},
			{PID: 23764, PPID: 1, Name: bin},
		},
		argv: map[int][]string{
			17120: {`\\?\C:\Users\u\.codex\packages\app-server-daemon\releases\0.173.0-x86_64-pc-windows-msvc\bin\codex.exe`, "app-server", "--listen", "unix://", "--managed-daemon"},
			23764: {`\\?\C:\Users\u\.codex\packages\app-server-daemon\releases\0.173.0-x86_64-pc-windows-msvc\bin\codex.exe`, "app-server", "daemon", "pid-update-loop"},
		},
	}
	disc.ScanPassiveProcesses(context.Background())
	if got := log.all(); len(got) != 0 {
		t.Fatalf("expected app-server daemon processes to be ignored, got %+v", got)
	}
}
