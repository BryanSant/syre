package shells

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/activity"
	"github.com/BryanSant/syre/internal/worker/ownership"
)

// fakeSource is a scripted process table.
type fakeSource struct {
	mu    sync.Mutex
	procs map[int]Proc
	argv  map[int][]string
	err   error
}

func newFake() *fakeSource {
	return &fakeSource{procs: map[int]Proc{}, argv: map[int][]string{}}
}

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func (f *fakeSource) add(pid, ppid, pgid int, name string, startSec int, argv ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[pid] = Proc{PID: pid, PPID: ppid, PGID: pgid, Name: name, Start: t0.Add(time.Duration(startSec) * time.Second)}
	f.argv[pid] = argv
}

func (f *fakeSource) rm(pids ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pids {
		delete(f.procs, p)
	}
}

func (f *fakeSource) reparent(pid, ppid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.procs[pid]
	p.PPID = ppid
	f.procs[pid] = p
}

func (f *fakeSource) setCPU(pid int, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.procs[pid]
	p.CPU, p.CPUKnown = d, true
	f.procs[pid] = p
}

func (f *fakeSource) Snapshot() ([]Proc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := make([]Proc, 0, len(f.procs))
	for _, p := range f.procs {
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeSource) Details(*Proc) {}

func (f *fakeSource) Argv(pid int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.argv[pid]
}

type fakeKiller struct {
	src        *fakeSource
	terminated []int
	killed     []int
	ignoreTerm map[int]bool
}

func (k *fakeKiller) Terminate(pid int) error {
	k.terminated = append(k.terminated, pid)
	if !k.ignoreTerm[pid] {
		k.src.rm(pid)
	}
	return nil
}

func (k *fakeKiller) Kill(pid int) error {
	k.killed = append(k.killed, pid)
	k.src.rm(pid)
	return nil
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time      { return c.now }
func (c *clock) add(d time.Duration) { c.now = c.now.Add(d) }

func newTracker(src *fakeSource) (*Tracker, *clock, *fakeKiller, *[]func()) {
	c := &clock{now: t0.Add(time.Hour)}
	k := &fakeKiller{src: src, ignoreTerm: map[int]bool{}}
	var later []func()
	tr := New(Options{Source: src, Killer: k, Now: c.Now, AfterFunc: func(_ time.Duration, f func()) { later = append(later, f) }})
	return tr, c, k, &later
}

func pids(list []ownership.Proc) []int {
	var out []int
	for _, s := range list {
		out = append(out, s.PID)
	}
	return out
}

// shellList is the shell nodes of a report, oldest first.
func shellList(r activity.Procs) []ownership.Proc {
	var out []ownership.Proc
	for _, p := range r {
		if p.Kind == protocol.NodeShell {
			out = append(out, p)
		}
	}
	return out
}

func shellCount(r activity.Procs) int { return len(shellList(r)) }

func busyCount(r activity.Procs) int {
	n := 0
	for _, p := range shellList(r) {
		if p.Busy {
			n++
		}
	}
	return n
}

// TestTickReportsServersAndNestedAgents: the tracker follows every node of the tree,
// each under its parent: the MCP server under the agent, a nested agent under the shell
// that started it, that agent's own shell under it.
func TestTickReportsServersAndNestedAgents(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "cmd.exe", 1, "cmd.exe", "/c", "npx ^@playwright/mcp@latest^")
	src.add(120, 100, 100, "bash", 2, "bash", "-c", "grok -p hi")
	src.add(121, 120, 100, "grok", 3, "grok", "-p", "hi")
	src.add(122, 121, 100, "zsh", 4, "zsh", "-c", "ls")
	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]
	type row struct {
		pid, parent int
		kind        protocol.NodeKind
	}
	var rows []row
	for _, p := range got {
		rows = append(rows, row{p.PID, p.Parent, p.Kind})
	}
	want := []row{{110, 0, protocol.NodeServer}, {120, 0, protocol.NodeShell}, {121, 120, protocol.NodeAgent}, {122, 121, protocol.NodeShell}}
	if !slices.Equal(rows, want) {
		t.Fatalf("tree %+v, want %+v", rows, want)
	}
	// Kill all stops the shells only, never the agent's own servers.
	if pids, err := tr.Kill("chat:a", nil); err != nil || slices.Contains(pids, 110) {
		t.Fatalf("kill all: %v %v", pids, err)
	}
}

func TestTrackerCountsShellsUnderTheAgent(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(101, 100, 100, "node", 1)                                                                                                                             // MCP helper: not a shell
	src.add(110, 100, 100, "zsh", 10, "/bin/zsh", "-c", "-l", "source /h/.claude/shell-snapshots/s.sh && eval 'go test ./...' \\< /dev/null && pwd -P >| /tmp/c") // busy
	src.add(111, 110, 100, "go", 11)
	src.add(112, 110, 100, "bash", 12, "bash", "x.sh")          // nested shell: belongs to 110
	src.add(120, 101, 100, "sh", 20, "sh", "-c", "npm run dev") // under a helper: still counts
	tr, _, _, _ := newTracker(src)

	ch := tr.Tick(map[string]int{"chat:a": 100})
	got, ok := ch["chat:a"]
	if !ok {
		t.Fatalf("no report: %v", ch)
	}
	if shellCount(got) != 2 || busyCount(got) != 1 {
		t.Fatalf("count/busy = %d/%d, want 2/1 (%+v)", shellCount(got), busyCount(got), shellList(got))
	}
	if !slices.Equal(pids(shellList(got)), []int{110, 120}) {
		t.Fatalf("pids = %v", pids(shellList(got)))
	}
	if shellList(got)[0].Command != "go test ./..." || shellList(got)[1].Command != "npm run dev" {
		t.Fatalf("commands = %q, %q", shellList(got)[0].Command, shellList(got)[1].Command)
	}
	if !shellList(got)[0].Busy || shellList(got)[1].Busy {
		t.Fatalf("busy flags = %v %v", shellList(got)[0].Busy, shellList(got)[1].Busy)
	}

	// Nothing changed: no report.
	if ch := tr.Tick(map[string]int{"chat:a": 100}); len(ch) != 0 {
		t.Fatalf("unchanged tick reported %v", ch)
	}

	// The test run ends: the shell exits (the tool call returned); the dev server's
	// shell keeps running in the background and keeps counting.
	src.rm(111, 112, 110)
	ch = tr.Tick(map[string]int{"chat:a": 100})
	if got := ch["chat:a"]; shellCount(got) != 1 || busyCount(got) != 0 || shellList(got)[0].PID != 120 {
		t.Fatalf("after exit: %+v", got)
	}
}

func TestTrackerOrphanedBackgroundJob(t *testing.T) {
	// `sleep 300 &` in a Bash call: the shell exits, sleep is reparented to init but
	// stays in the agent's process group.
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(130, 1, 100, "sleep", 30, "/bin/sleep", "300")
	src.add(140, 1, 140, "other", 30) // someone else's process
	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"task:t": 100})["task:t"]
	if shellCount(got) != 1 || shellList(got)[0].PID != 130 || shellList(got)[0].Command != "sleep 300" || !shellList(got)[0].Busy {
		t.Fatalf("orphan: %+v", got)
	}
}

func TestTrackerDanglingAfterSessionEnds(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "vite dev")
	src.add(111, 110, 100, "node", 11)
	tr, _, _, _ := newTracker(src)
	if got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]; shellCount(got) != 1 || shellList(got)[0].Dangling {
		t.Fatalf("running: %+v", got)
	}
	// The agent exits; its shell is reparented and keeps running.
	src.rm(100)
	src.reparent(110, 1)
	got, ok := tr.Tick(map[string]int{})["chat:a"]
	if !ok || shellCount(got) != 1 || !shellList(got)[0].Dangling || !shellList(got)[0].Busy {
		t.Fatalf("dangling: %+v (reported %v)", got, ok)
	}
	if ch := tr.Tick(nil); len(ch) != 0 {
		t.Fatalf("unchanged dangling tick reported %v", ch)
	}
	// It exits: one last report of zero, then the session is forgotten.
	src.rm(110, 111)
	got, ok = tr.Tick(nil)["chat:a"]
	if !ok || shellCount(got) != 0 || len(shellList(got)) != 0 {
		t.Fatalf("gone: %+v (reported %v)", got, ok)
	}
	if len(tr.sessions) != 0 {
		t.Fatalf("session kept: %v", tr.sessions)
	}
	if ch := tr.Tick(nil); len(ch) != 0 {
		t.Fatalf("forgotten session reported %v", ch)
	}
}

func TestTrackerPidReuseIsNotTheSameShell(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "make")
	tr, _, _, _ := newTracker(src)
	tr.Tick(map[string]int{"chat:a": 100})
	src.rm(100, 110)
	src.add(110, 1, 110, "bash", 500, "bash") // a new process got the pid
	got := tr.Tick(nil)["chat:a"]
	if shellCount(got) != 0 {
		t.Fatalf("reused pid counted: %+v", got)
	}
}

func TestTrackerBusyFromCPU(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "while :; do :; done")
	src.setCPU(110, time.Second)
	tr, c, _, _ := newTracker(src)
	if got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]; busyCount(got) != 0 {
		t.Fatalf("first tick busy without a baseline: %+v", got)
	}
	c.add(time.Second)
	src.setCPU(110, 1900*time.Millisecond) // 90% of the tick
	got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]
	if busyCount(got) != 1 || !shellList(got)[0].Since.Equal(c.now.UTC()) {
		t.Fatalf("spinning shell not busy: %+v", got)
	}
	c.add(time.Second)
	got = tr.Tick(map[string]int{"chat:a": 100})["chat:a"]
	if busyCount(got) != 0 {
		t.Fatalf("idle shell busy: %+v", got)
	}
}

func TestTrackerStaleParentLink(t *testing.T) {
	// Windows: a child whose recorded parent pid now belongs to a newer process.
	src := newFake()
	src.add(100, 1, 0, "claude.exe", 50)
	src.add(110, 100, 0, "cmd.exe", 10, "cmd.exe", "/c", "dir") // older than its "parent"
	src.add(120, 100, 0, "pwsh.exe", 60, "pwsh.exe", "-Command", "Get-ChildItem")
	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"chat:w": 100})["chat:w"]
	if shellCount(got) != 1 || shellList(got)[0].PID != 120 || shellList(got)[0].Command != "Get-ChildItem" {
		t.Fatalf("stale link: %+v", got)
	}
}

func TestTrackerSnapshotErrorKeepsState(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash")
	tr, _, _, _ := newTracker(src)
	tr.Tick(map[string]int{"chat:a": 100})
	src.err = errors.New("boom")
	if ch := tr.Tick(map[string]int{}); ch != nil {
		t.Fatalf("error tick reported %v", ch)
	}
	if len(tr.sessions["chat:a"].shells) != 1 {
		t.Fatal("state lost on a failed snapshot")
	}
}

func TestTrackerCapsTheList(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	for i := range 30 {
		src.add(200+i, 100, 100, "sh", 10+i, "sh", "-c", "sleep 1")
	}
	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]
	if shellCount(got) != 30 || len(shellList(got)) != 30 {
		t.Fatalf("count %d list %d", shellCount(got), len(shellList(got)))
	}
}

func TestKillOnlyTheSessionsShells(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "vite")
	src.add(111, 110, 100, "node", 11)
	src.add(112, 111, 100, "esbuild", 12)
	src.add(120, 100, 100, "bash", 20, "bash", "-c", "tsc -w")
	src.add(200, 1, 200, "bash", 5) // another session's shell
	tr, _, k, later := newTracker(src)
	tr.Tick(map[string]int{"chat:a": 100, "chat:b": 300})

	// Wrong start time (the pid was reused since the browser saw it): refused.
	if _, err := tr.Kill("chat:a", []protocol.ShellIdent{{PID: 110, StartedAt: t0.Add(99 * time.Second)}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale ident: %v", err)
	}
	// Not this session's shell: refused.
	if _, err := tr.Kill("chat:a", []protocol.ShellIdent{{PID: 200, StartedAt: t0.Add(5 * time.Second)}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign pid: %v", err)
	}
	if len(k.terminated) != 0 {
		t.Fatalf("terminated %v", k.terminated)
	}

	k.ignoreTerm[112] = true // esbuild ignores SIGTERM
	got, err := tr.Kill("chat:a", []protocol.ShellIdent{{PID: 110, StartedAt: t0.Add(10 * time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{110, 111, 112}) {
		t.Fatalf("signalled %v", got)
	}
	if len(*later) != 1 {
		t.Fatalf("no forced kill scheduled")
	}
	(*later)[0]()
	if !slices.Equal(k.killed, []int{112}) {
		t.Fatalf("forced %v, want only the survivor", k.killed)
	}

	// Clean up all: the rest of the session.
	got, err = tr.Kill("chat:a", nil)
	if err != nil || !slices.Equal(got, []int{120}) {
		t.Fatalf("all: %v %v", got, err)
	}
}

func TestIgnoresMCPServerShells(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude.exe", 0)
	// Windows Claude stdio MCP servers wrapped in cmd.exe with ^ escaping.
	src.add(110, 100, 100, "cmd.exe", 1, "cmd.exe", "/d", "/s", "/c", "npx ^@playwright/mcp@latest^")
	src.add(111, 110, 100, "node.exe", 2)
	src.add(120, 100, 100, "cmd.exe", 3, "cmd.exe", "/c", "npx", "^chrome-devtools-mcp@1.11.0^")
	// Regular user shell command must still be tracked.
	src.add(130, 100, 100, "bash.exe", 4, "bash.exe", "-c", "go test ./...")

	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"chat:a": 100})["chat:a"]
	if shellCount(got) != 1 || len(shellList(got)) != 1 || shellList(got)[0].PID != 130 {
		t.Fatalf("expected only user shell PID 130, got count=%d list=%+v", shellCount(got), shellList(got))
	}
}

func TestCleanCommand(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"/bin/zsh", "-c", "-l", "source /Users/u/.claude/shell-snapshots/snapshot-zsh-1.sh && setopt NO_EXTENDED_GLOB 2>/dev/null || true && eval 'go test ./...' \\< /dev/null && pwd -P >| /var/folders/x/claude-ab-cwd"}, "go test ./..."},
		{[]string{"/bin/bash", "-c", "-l", "source /h/.claude/shell-snapshots/s.sh && shopt -u extglob 2>/dev/null || true && eval 'echo it'\\''s && sleep 1' < /dev/null && pwd -P >| /tmp/c"}, "echo it's && sleep 1"},
		// claude 2.1.33x, as seen in ps (zsh -c, no -l; the snapshot may be absent).
		{[]string{"/bin/zsh", "-c", `source /Users/u/.claude/shell-snapshots/snapshot-zsh-1795407075142-ma2t8r.sh 2>/dev/null || true && \builtin setopt NO_EXTENDED_GLOB NO_BARE_GLOB_QUAL NO_BRACE_CCL NO_MAGIC_EQUAL_SUBST NO_EQUALS 2>/dev/null || true && { \builtin unalias -- 'which'; \builtin unset -f -- 'which'; } >/dev/null 2>&1 || true && { \builtin unalias -- 'unsetenv'; \builtin unset -f -- 'unsetenv'; } >/dev/null 2>&1 || true && eval 'cd /repo && npm run dev -- --port 5173' < /dev/null && pwd -P >| /var/tmp/claude-ce03-cwd`}, "cd /repo && npm run dev -- --port 5173"},
		{[]string{"/bin/zsh", "-c", `\builtin setopt NO_EXTENDED_GLOB 2>/dev/null || true && { \builtin unalias -- 'which'; \builtin unset -f -- 'which'; } >/dev/null 2>&1 || true && eval 'sleep 25 && echo it'"'"'s done | wc -c' < /dev/null && pwd -P >| /var/tmp/claude-f54a-cwd`}, "sleep 25 && echo it's done | wc -c"},
		// claude Git Bash wrapper on Windows: TEMP/TMP export + parenthesized eval.
		{[]string{"bash.exe", "-c", `export TEMP=/var/tmp TMP=/var/tmp && ( eval 'go test ./...' < /dev/null ) && pwd -P >| /tmp/claude-cwd`}, "go test ./..."},
		{[]string{"bash.exe", "-c", `{ export TEMP=/var/tmp TMP=/var/tmp && ( eval 'npm run dev' < /dev/null ); } && pwd -P >| /tmp/claude-cwd`}, "npm run dev"},
		// cmd.exe caret escaping around MCP server package names.
		{[]string{"cmd.exe", "/c", "npx", "^@playwright/mcp@latest^"}, "npx @playwright/mcp@latest"},
		{[]string{"cmd.exe", "/c", "npx ^chrome-devtools-mcp@1.11.0^"}, "npx chrome-devtools-mcp@1.11.0"},
		{[]string{"/bin/zsh", "-c", `SNAPSHOT_FILE=/Users/u/.claude/shell-snapshots/snapshot-zsh-1.sh source "/Users/u/.zshrc" < /dev/null # First, create/clear the snapshot file`}, "claude: shell snapshot"},
		{[]string{"bash", "-lc", "npm run dev"}, "npm run dev"},
		{[]string{"sh", "-c", "--", "make -j8", "sh"}, "make -j8"},
		{[]string{"cmd.exe", "/c", "dir", "/s"}, "dir /s"},
		{[]string{"pwsh.exe", "-NoProfile", "-Command", "Get-ChildItem", "-Recurse"}, "Get-ChildItem -Recurse"},
		{[]string{"/bin/zsh"}, "/bin/zsh"},
		{[]string{"/usr/local/bin/node", "server.js", "--port", "3000"}, "node server.js --port 3000"},
		{nil, ""},
		{[]string{`C:\Program Files\nodejs\node.exe`, "server.js"}, "node.exe server.js"},
		// Windows, split the way the C runtime splits a command line.
		{[]string{`C:\WINDOWS\system32\cmd.exe`, "/d", "/s", "/c", "go test ./..."}, "go test ./..."},
		{[]string{`C:\WINDOWS\system32\cmd.exe`, "/d", "/s", "/c", `C:\Program`, `Files\nodejs\npx.cmd -y @playwright/mcp@latest`}, `C:\Program Files\nodejs\npx.cmd -y @playwright/mcp@latest`},
		{[]string{"CMD.EXE", "/C", "echo", "a^&b"}, "echo a&b"},
		{[]string{`C:\Program Files\PowerShell\7\pwsh.exe`, "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", "Get-ChildItem -Recurse | Select-Object -First 3"}, "Get-ChildItem -Recurse | Select-Object -First 3"},
		{[]string{"pwsh", "-c", "Get-ChildItem", "-Recurse"}, "Get-ChildItem -Recurse"},
		{[]string{"pwsh", "-com", "Invoke-Pester"}, "Invoke-Pester"},
		// -EncodedCommand is base64 of UTF-16LE: "dotnet test" and "Write-Host 'héllo 世界'".
		{[]string{"powershell.exe", "-NoLogo", "-EncodedCommand", "ZABvAHQAbgBlAHQAIAB0AGUAcwB0AA=="}, "dotnet test"},
		{[]string{"powershell.exe", "-enc", "VwByAGkAdABlAC0ASABvAHMAdAAgACcAaADpAGwAbABvACAAFk5MdScA"}, "Write-Host 'héllo 世界'"},
		{[]string{"pwsh", "-e", "not base64!"}, "pwsh -e not base64!"},
		{[]string{"pwsh.exe", "-NoProfile", "-File", `C:\x\build.ps1`}, `pwsh.exe -NoProfile -File C:\x\build.ps1`},
		// wsl.exe runs a command in a distro: its options go, the command stays.
		{[]string{`C:\WINDOWS\system32\wsl.exe`, "-d", "Ubuntu", "--", "bash", "-lc", "cd ~/src && make test"}, "cd ~/src && make test"},
		{[]string{"wsl.exe", "--distribution", "Debian", "--user", "root", "--cd", "/srv", "-e", "go", "test", "./..."}, "go test ./..."},
		{[]string{"wsl", "ls", "-la"}, "ls -la"},
		{[]string{"wsl.exe", "-d", "Ubuntu"}, "wsl.exe -d Ubuntu"},
		{[]string{"wsl.exe", "--list", "--verbose"}, "wsl.exe --list --verbose"},
		// Nested wrappers.
		{[]string{"cmd.exe", "/c", `C:\Program Files\Git\bin\bash.exe`, "-lc", "npm run build"}, "npm run build"},
		{[]string{"cmd.exe", "/c", "wsl.exe", "-d", "Ubuntu", "--", "bash", "-c", "pytest -q"}, "pytest -q"},
		{[]string{"bash", "-lc", `zsh -c "sh -c 'cargo test --workspace'"`}, "cargo test --workspace"},
		{[]string{"bash", "-c", "bash -c 'npm test' && echo done"}, "bash -c 'npm test' && echo done"},
		{[]string{"bash", "-c", `bash -c "$CMD"`}, `bash -c "$CMD"`},
		{[]string{"bash", "-c", "bash ./ci.sh"}, "bash ./ci.sh"},
		// Commands under login-shell init keep only the command.
		{[]string{"/bin/bash", "--login", "-c", "go vet ./..."}, "go vet ./..."},
		{[]string{"zsh", "-l", "-i", "-c", "pnpm dev"}, "pnpm dev"},
		{[]string{"bash", "-lc", "echo héllo 世界 && ./build.sh"}, "echo héllo 世界 && ./build.sh"},
		// A script's own arguments are not shell options.
		{[]string{"bash", "bench.sh", "-cpu", "4"}, "bash bench.sh -cpu 4"},
		{[]string{"bash", "-o", "pipefail", "-c", "make test"}, "make test"},
	}
	for _, c := range cases {
		if got := CleanCommand(c.argv); got != c.want {
			t.Errorf("CleanCommand(%q) = %q, want %q", c.argv, got, c.want)
		}
	}
	long := make([]byte, 1000)
	for i := range long {
		long[i] = 'x'
	}
	if got := CleanCommand([]string{"sh", "-c", string(long)}); len([]rune(got)) != maxCommand {
		t.Errorf("cap: %d runes", len([]rune(got)))
	}
}

func TestTrackerRereadsArgvCaughtBeforeExec(t *testing.T) {
	// A snapshot between fork and exec shows the parent's image: a bare "sh" with no
	// arguments. The command must be read again once exec has replaced it.
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(150, 100, 100, "sh", 3600, "sh") // started just now (the clock is t0+1h)
	tr, c, _, _ := newTracker(src)
	if got := tr.Tick(map[string]int{"task:t": 100})["task:t"]; shellCount(got) != 1 || shellList(got)[0].Command != "sh" {
		t.Fatalf("first tick: %+v", got)
	}
	src.mu.Lock()
	src.argv[150] = []string{"sh", "-c", "sleep 300; true"}
	src.mu.Unlock()
	c.add(time.Second)
	if got := tr.Tick(map[string]int{"task:t": 100})["task:t"]; shellList(got)[0].Command != "sleep 300; true" {
		t.Fatalf("after exec: %+v", got)
	}
	// Settled now: a later change to argv (a process rewriting its title) is ignored.
	src.mu.Lock()
	src.argv[150] = []string{"renamed"}
	src.mu.Unlock()
	c.add(5 * time.Second)
	if ch := tr.Tick(map[string]int{"task:t": 100}); len(ch) != 0 {
		t.Fatalf("settled command changed: %v", ch)
	}
}

// grok 2.0 runs its agent host under a /bin/sh supervisor script: not a shell of the
// session's, but the agent host's own shells under it are.
func TestTrackerLooksThroughGrokSupervisor(t *testing.T) {
	src := newFake()
	src.add(200, 1, 200, "agent-host-2.0.5", 0, "grok", "-m", "grok-4.6")
	src.add(201, 200, 200, "bash", 1, "/bin/sh", "-c", "\nsocket=$1\n...", "grok-agent-host-supervisor", "/h/.grok/agent-host/daemon-200.sock")
	src.add(202, 201, 200, "node", 2, "/h/.grok/runtime/x/node/bin/node", "agent-host.js")
	src.add(203, 201, 203, "sh", 2, "/bin/sh", "-c", "\ncommand -p cat || exit\ncommand -p sleep \"$stop_bound\" || exit\n") // its watcher
	src.add(204, 203, 203, "cat", 2)
	src.add(210, 202, 200, "zsh", 10, "/bin/zsh", "-c", "sleep 20; cat a.txt")
	src.add(211, 210, 200, "sleep", 11)
	tr, _, _, _ := newTracker(src)
	got := tr.Tick(map[string]int{"obs:g": 200})["obs:g"]
	if shellCount(got) != 1 || !slices.Equal(pids(shellList(got)), []int{210}) {
		t.Fatalf("shells = %+v, want only the agent host's zsh", shellList(got))
	}
}

// A secret in a shell's argv is redacted where the command enters the tracker: the
// report is spooled and sent to the hub.
func TestTrackerRedactsShellCommands(t *testing.T) {
	src := newFake()
	src.add(100, 1, 100, "claude", 0)
	src.add(110, 100, 100, "bash", 10, "bash", "-c", "mysql -uroot -phunter2 shop")
	tr, _, _, _ := newTracker(src)
	got := shellList(tr.Tick(map[string]int{"chat:a": 100})["chat:a"])
	if len(got) != 1 || got[0].Command != "mysql -uroot -p… shop" {
		t.Fatalf("shells = %+v, want the password redacted", got)
	}
}
