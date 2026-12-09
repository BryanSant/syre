package ownership

import (
	"encoding/json/v2"
	"errors"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// fakeProc is one process of a fakeTree.
type fakeProc struct {
	PID   int       `json:"pid"`
	PPID  int       `json:"ppid"`
	PGID  int       `json:"pgid,omitempty"`
	Start time.Time `json:"start"`
	Name  string    `json:"name"`
	Argv  []string  `json:"argv"`
}

// fakeTree is a process table as an OS would list it: children whose parent started
// after them are stale links (pid reuse) and are left out.
type fakeTree map[int]fakeProc

func (t fakeTree) Children(pid int) []int {
	parent, ok := t[pid]
	var out []int
	for _, p := range t {
		if p.PPID != pid || p.PID == pid {
			continue
		}
		if ok && p.Start.Before(parent.Start) {
			continue // a stale parent link: the parent's pid was reused
		}
		out = append(out, p.PID)
	}
	slices.Sort(out)
	return out
}
func (t fakeTree) Name(pid int) string   { return t[pid].Name }
func (t fakeTree) Argv(pid int) []string { return t[pid].Argv }
func (t fakeTree) Parent(pid int) int    { return t[pid].PPID }
func (t fakeTree) Group(root int) []int {
	r, ok := t[root]
	if !ok || r.PGID != root {
		return nil
	}
	var out []int
	for _, p := range t {
		if p.PGID == root {
			out = append(out, p.PID)
		}
	}
	slices.Sort(out)
	return out
}

func readJSON[T any](t *testing.T, path string) T {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAgentOf(t *testing.T) {
	argv := func(a ...string) func() []string { return func() []string { return a } }
	cases := []struct {
		name string
		argv func() []string
		want string
	}{
		{"claude", argv(), "claude"},
		{"/usr/local/bin/codex", argv(), "codex"},
		{"/usr/local/bin/codex", argv("codex", "app-server", "--listen", "unix://", "--managed-daemon"), ""},
		{"/usr/local/bin/codex", argv("codex", "app-server", "daemon", "pid-update-loop"), ""},
		{"/usr/local/bin/codex", argv("codex", "mcp-server"), ""},
		{"codex", argv("/home/u/.codex/packages/app-server-daemon/releases/0.173.0/bin/codex"), ""},
		// claude's daemon and the pty host of a background session run no conversation;
		// the session under them does.
		{"claude", argv("claude", "daemon", "run", "--json-path", "/home/u/.claude/daemon.json"), ""},
		{"claude", argv("claude", "--bg-pty-host", "/tmp/cc-daemon-pty", "243", "69", "--", "claude", "--session-id", "s"), ""},
		{"claude", argv("claude", "--session-id", "s", "--fork-session", "--resume", "/p/old.jsonl"), "claude"},
		{"2.1.339", argv("/Users/u/.local/bin/claude", "--bg-pty-host", "/tmp/pty", "--", "claude"), ""},
		{"copilot", argv(), "copilot"},
		{"grok", argv(), "grok"},
		{"cursor-agent", argv(), "cursor"},
		// grok 2.0 on macOS: named after the binary its symlink points to.
		{"agent-host-2.0.5", argv("grok", "-m", "grok-4.6"), "grok"},
		{"agent-host-2.0.5", argv("/opt/other/agent-host"), ""},
		{"node", argv("node", "/usr/lib/node_modules/@github/copilot/index.js"), "copilot"},
		{"2.1.332", argv("/Users/u/.local/bin/claude", "--resume"), "claude"},
		{"2.1.332", argv("claude"), "claude"},
		{"1.2.3", argv("/opt/other/thing"), ""},
		{"MainThread", argv("copilot", "-p", "hi"), "copilot"},
		{"MainThread", argv("/usr/bin/something"), ""},
		// An editor's Copilot language server is not the copilot CLI.
		{"node", argv("node", "/home/u/.vscode/extensions/github.copilot/node_modules/@github/copilot-language-server/dist/language-server.js"), ""},
		{"node", argv("node", "server.js"), ""},
		// The agents added with opencode, kiro and pi.
		{"opencode", argv(), "opencode"},
		{"/home/u/.npm-global/lib/node_modules/opencode-ai/bin/opencode.exe", argv(), "opencode"},
		{"kiro-cli", argv("kiro-cli", "chat"), "kiro"},
		{"kiro", argv(), ""}, // the Kiro IDE, not its CLI
		{"pi", argv(), "pi"},
		{"node", argv("node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js", "--mode", "rpc"), "pi"},
		{"node", argv("node", "/usr/lib/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"), "pi"},
		{"node-MainThread", argv("node", "/home/u/.npm-global/bin/pi"), "pi"},
		{"node", argv("node", "/home/u/.npm-global/bin/copilot", "-p", "hi"), "copilot"},
		{"node", argv("node", "/home/u/projects/pie/index.js"), ""},
		{"zsh", argv(), ""},
	}
	if runtime.GOOS != "windows" {
		// macOS's desktop app is "Claude"; the CLI is "claude".
		cases = append(cases, struct {
			name string
			argv func() []string
			want string
		}{"Claude", argv(), ""})
	} else {
		cases = append(cases, []struct {
			name string
			argv func() []string
			want string
		}{
			{"claude.exe", argv(`C:\Users\u\.local\bin\claude.exe`), "claude"},
			{"claude.exe", argv(`C:\Users\u\AppData\Local\AnthropicClaude\app-1.0\claude.exe`), ""},
			{"node.exe", argv(`node.exe`, `C:\Users\u\AppData\Roaming\npm\node_modules\@github\copilot\index.js`), "copilot"},
			{"codex.exe", argv(`\\?\C:\Users\u\.codex\packages\app-server-daemon\releases\0.173.0-x86_64-pc-windows-msvc\bin\codex.exe`, "app-server", "--listen", "unix://", "--managed-daemon"), ""},
			{"agy.exe", argv(`C:\Users\u\AppData\Local\agy\bin\agy.exe`), "agy"},
		}...)
	}
	for _, c := range cases {
		if got := AgentOf(c.name, c.argv); got != c.want {
			t.Errorf("AgentOf(%q, %v) = %q, want %q", c.name, c.argv(), got, c.want)
		}
	}
}

func TestIsShell(t *testing.T) {
	for _, n := range []string{"sh", "bash", "-zsh", "/bin/zsh", "fish", "dash", "pwsh", "powershell.exe", "cmd.exe", "CMD.EXE", "bash.exe"} {
		if !IsShell(n) {
			t.Errorf("%q is a shell", n)
		}
	}
	for _, n := range []string{"node", "claude", "sleep", "bashful", "python"} {
		if IsShell(n) {
			t.Errorf("%q is not a shell", n)
		}
	}
}

func TestIsServerArgv(t *testing.T) {
	yes := [][]string{
		{"cmd.exe", "/d", "/s", "/c", `npx ^"chrome-devtools-mcp@1.11.0^"`},
		{"cmd.exe", "/d", "/s", "/c", "npx ^@playwright/mcp@latest^"},
		{"node.exe", `C:\Program Files\nodejs\node_modules\npm\bin\npx-cli.js`, "@playwright/mcp@latest"},
		{"npx", "-y", "@modelcontextprotocol/server-filesystem", "/tmp"},
		{"uvx", "mcp-server-fetch"},
		{"sh", "-c", "npx -y mcp-remote https://example.com/sse"},
		{"gopls", "serve"},
		{"node", "/x/node_modules/typescript-language-server/lib/cli.mjs", "--stdio"},
		{"node", "/x/.npm/_npx/1/node_modules/@playwright/mcp/cli.js"},
		{"node", "/x/node_modules/chrome-devtools-mcp/build/index.js"},
	}
	for _, a := range yes {
		if !IsServerArgv(a) {
			t.Errorf("%q is a server", a)
		}
	}
	no := [][]string{
		{"bash", "-c", "go test ./..."},
		{"cmd.exe", "/d", "/s", "/c", `""C:\WINDOWS\System32\chcp.com" 65001 >nul & "pwsh.exe" -Command x"`},
		{"node", "server.js"},
		{"npx", "vitest"},
		{"node", "./scripts/mcp/build.js"},
		{"bash", "-c", "python3 tools/my-mcp/gen.py"},
		nil,
	}
	for _, a := range no {
		if IsServerArgv(a) {
			t.Errorf("%q is not a server", a)
		}
	}
}

// TestWalkClaudeOnWindows is the real tree under a claude.exe on Windows: its two MCP
// servers (cmd.exe /c npx …) are servers, not shells; the PowerShell launcher of a tool
// call is the one shell; its processes are its own.
func TestWalkClaudeOnWindows(t *testing.T) {
	fx := readJSON[claudeFixture](t, "testdata/claude-windows.json")
	got := Walk(fx.tree(), fx.Root, nil)
	want := []ProcNode{
		{PID: 1088, Kind: protocol.NodeServer},
		{PID: 26184, Kind: protocol.NodeShell},
		{PID: 26980, Kind: protocol.NodeServer},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walk = %+v\nwant %+v", got, want)
	}
}

func TestWalkNestedAgents(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(1_800_000_000+int64(s), 0) }
	tr := fakeTree{
		10: {PID: 10, PPID: 1, Start: at(0), Name: "claude"},
		11: {PID: 11, PPID: 10, Start: at(1), Name: "claude"}, // its helper
		12: {PID: 12, PPID: 11, Start: at(2), Name: "bash", Argv: []string{"bash", "-c", "make"}},
		20: {PID: 20, PPID: 10, Start: at(3), Name: "bash", Argv: []string{"bash", "-c", "grok -p hi"}},
		21: {PID: 21, PPID: 20, Start: at(4), Name: "grok"},
		22: {PID: 22, PPID: 21, Start: at(5), Name: "zsh", Argv: []string{"zsh", "-c", "ls"}},
		23: {PID: 23, PPID: 21, Start: at(5), Name: "node", Argv: []string{"node", "x/node_modules/@modelcontextprotocol/server-git/index.js"}},
		30: {PID: 30, PPID: 10, Start: at(6), Name: "node", Argv: []string{"node", "sandbox.js"}},
		31: {PID: 31, PPID: 30, Start: at(7), Name: "sh", Argv: []string{"sh", "-c", "sleep 9"}},
		// A process whose parent pid 10 was reused by a later process: not under it.
		40: {PID: 40, PPID: 10, Start: at(-5), Name: "bash"},
	}
	got := Walk(tr, 10, nil)
	want := []ProcNode{
		{PID: 20, Kind: protocol.NodeShell},
		{PID: 21, Parent: 20, Kind: protocol.NodeAgent, Agent: "grok"},
		{PID: 12, Kind: protocol.NodeShell},
		{PID: 22, Parent: 21, Kind: protocol.NodeShell},
		{PID: 23, Parent: 21, Kind: protocol.NodeServer},
		{PID: 31, Kind: protocol.NodeShell},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walk = %+v\nwant %+v", got, want)
	}
	// A nested agent that is a session of its own is a link: its tree is its session's.
	got = Walk(tr, 10, func(pid int) bool { return pid == 21 })
	for _, n := range got {
		if n.PID == 22 || n.PID == 23 {
			t.Fatalf("walked into a linked session: %+v", got)
		}
		if n.PID == 21 && !n.Link {
			t.Fatalf("not a link: %+v", n)
		}
	}
}

type claudeFixture struct {
	Root      int        `json:"root"`
	Procs     []fakeProc `json:"procs"`
	Subagents []struct {
		ID                string    `json:"id"`
		AgentTaskID       string    `json:"agent_task_id"`
		ParentAgentTaskID string    `json:"parent_agent_task_id"`
		Title             string    `json:"title"`
		AgentType         string    `json:"agent_type"`
		Background        bool      `json:"background"`
		StartedAt         time.Time `json:"started_at"`
		Call              *struct {
			ID      string    `json:"id"`
			Command string    `json:"command"`
			At      time.Time `json:"at"`
		} `json:"call"`
	} `json:"subagents"`
}

func (f claudeFixture) tree() fakeTree {
	t := fakeTree{}
	for _, p := range f.Procs {
		t[p.PID] = p
	}
	return t
}

// TestBuildClaudeBackgroundSubagent is the real session: the background sub-agent is
// listed; its tool call's shell nests under it (claude on Windows hides the command in an
// environment variable, so the call's time claims it); the MCP servers hang under the
// session; the sub-agent whose parent finished is held back, never shown at the top.
func TestBuildClaudeBackgroundSubagent(t *testing.T) {
	fx := readJSON[claudeFixture](t, "testdata/claude-windows.json")
	tree := fx.tree()
	var in Input
	for _, s := range fx.Subagents {
		in.Reported = append(in.Reported, protocol.ActivityNode{ID: s.ID, ParentID: s.ParentAgentTaskID, Kind: protocol.NodeSubagent,
			Title: s.Title, AgentType: s.AgentType, AgentTaskID: s.AgentTaskID, Background: s.Background,
			State: protocol.NodeWorking, StartedAt: s.StartedAt, ToolCallID: s.ID})
		if s.Call != nil {
			in.Calls = append(in.Calls, Call{Owner: s.ID, ID: s.Call.ID, Command: s.Call.Command, At: s.Call.At})
		}
	}
	for _, n := range Walk(tree, fx.Root, nil) {
		in.Procs = append(in.Procs, Proc{ProcNode: n, Start: tree[n.PID].Start, Busy: true})
	}
	nodes, held := Build(in)
	if err := Check(nodes); err != nil {
		t.Fatal(err)
	}
	parent := map[string]string{}
	for _, n := range nodes {
		parent[n.ID] = n.ParentID
	}
	shell := protocol.ProcNodeID(26184, tree[26184].Start)
	if got := parent[shell]; got != "toolu_01Hus19yCLqJZa5ERH2UyPSc" {
		t.Errorf("tool call shell under %q, want the sub-agent", got)
	}
	for _, pid := range []int{1088, 26980} {
		id := protocol.ProcNodeID(pid, tree[pid].Start)
		if p, ok := parent[id]; !ok || p != "" {
			t.Errorf("server %d: parent %q (listed %v), want the session", pid, p, ok)
		}
	}
	if len(held) != 1 || held[0].ID != "toolu_014ddps6Yh8quEJ9LjRwSAC1" {
		t.Errorf("held = %+v, want the sub-agent whose parent isn't listed", held)
	}
	if len(nodes) != 4 {
		t.Errorf("nodes = %+v", nodes)
	}
}

type agyFixture struct {
	Passes []struct {
		At    time.Time `json:"at"`
		Alive []struct {
			PID   int       `json:"pid"`
			Start time.Time `json:"start"`
		} `json:"alive"`
		Convs []struct {
			ID      string    `json:"id"`
			Holder  int       `json:"holder"`
			Content bool      `json:"content"`
			At      time.Time `json:"at"`
		} `json:"convs"`
	} `json:"passes"`
}

// TestRowsAgyClear is the real /clear: the empty conversation agy opens is the same row
// (a "New session"), the cleared one its history at once; a placeholder left by an agy that exited is no
// row at all.
func TestRowsAgyClear(t *testing.T) {
	fx := readJSON[agyFixture](t, "testdata/agy-clear.json")
	r := NewRows()
	type result struct {
		rows  []Row
		place map[string]Place
	}
	var res []result
	for _, p := range fx.Passes {
		var alive []ProcRef
		start := map[int]time.Time{}
		for _, a := range p.Alive {
			alive = append(alive, Ref(a.PID, a.Start))
			start[a.PID] = a.Start
		}
		var convs []Conv
		for _, c := range p.Convs {
			cv := Conv{ID: c.ID, At: c.At}
			if c.Holder > 0 {
				cv.Live, cv.Holder = true, Ref(c.Holder, start[c.Holder])
			}
			convs = append(convs, cv)
		}
		rows, place := r.Resolve(alive, convs)
		res = append(res, result{rows, place})
	}
	keys := func(rows []Row) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Key+"→"+r.Current)
		}
		return out
	}
	const (
		look   = "223ecd46-c151-4a97-a09c-ca29453f15c2"
		clear  = "b82bcda7-2b45-41ef-b0a6-10e275ebcf97"
		before = "5a835662-ce9d-4d9e-a613-d799b9345164"
		left   = "e3578f15-6fb3-4b82-b3b3-4649f6130741"
		review = "ec0cd92b-cb87-4401-963d-e6c516aa5188"
	)
	want := [][]string{
		{look + "→" + look, before + "→" + before},
		{look + "→" + look, before + "→" + left},
		{look + "→" + look, review + "→" + review},
		{look + "→" + clear, review + "→" + review},
	}
	for i := range res {
		if got := keys(res[i].rows); !slices.Equal(got, want[i]) {
			t.Errorf("pass %d rows = %q\nwant %q", i, got, want[i])
		}
	}
	if p := res[3].place[look]; p.Role != RoleHistory || p.Row != look {
		t.Errorf("the cleared conversation: %+v, want history of its row", p)
	}
	if p := res[2].place[left]; p.Role != RoleNone {
		t.Errorf("the placeholder an exited agy left: %+v, want no row", p)
	}
	if p := res[1].place[left]; p.Role != RoleCurrent || p.Row != before {
		t.Errorf("the placeholder while its agy ran: %+v, want its row's current", p)
	}
}

func TestCheck(t *testing.T) {
	ok := []protocol.ActivityNode{{ID: "a"}, {ID: "b", ParentID: "a"}, {ID: "c", ParentID: "b"}}
	if err := Check(ok); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string][]protocol.ActivityNode{
		"orphan": {{ID: "a"}, {ID: "b", ParentID: "x"}},
		"dup":    {{ID: "a"}, {ID: "a"}},
		"cycle":  {{ID: "a", ParentID: "b"}, {ID: "b", ParentID: "a"}},
		"no id":  {{ID: ""}},
	} {
		if err := Check(bad); !errors.Is(err, ErrTree) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHoldbackLogsOnce(t *testing.T) {
	var h Holdback
	t0 := time.Unix(1_800_000_000, 0)
	n := []protocol.ActivityNode{{ID: "x", ParentID: "gone"}}
	if got := h.Note("chat:a", n, t0); len(got) != 0 {
		t.Fatal(got)
	}
	if got := h.Note("chat:a", n, t0.Add(HoldFor-time.Millisecond)); len(got) != 0 {
		t.Fatal(got)
	}
	if got := h.Note("chat:a", n, t0.Add(HoldFor)); len(got) != 1 {
		t.Fatalf("overdue = %+v", got)
	}
	if got := h.Note("chat:a", n, t0.Add(2*HoldFor)); len(got) != 0 {
		t.Fatalf("logged twice: %+v", got)
	}
	// Its parent came: forgotten; held again later starts over.
	h.Note("chat:a", nil, t0.Add(3*HoldFor))
	if got := h.Note("chat:a", n, t0.Add(3*HoldFor)); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestCapKeepsParents(t *testing.T) {
	var in Input
	in.Reported = append(in.Reported, protocol.ActivityNode{ID: "root-sub", Kind: protocol.NodeSubagent, State: protocol.NodeWorking})
	for i := range protocol.MaxNodes + 10 {
		in.Reported = append(in.Reported, protocol.ActivityNode{ID: "s" + string(rune('A'+i)), ParentID: "root-sub", Kind: protocol.NodeSubagent, State: protocol.NodeWorking})
	}
	nodes, _ := Build(in)
	if len(nodes) != protocol.MaxNodes {
		t.Fatalf("len = %d", len(nodes))
	}
	if err := Check(nodes); err != nil {
		t.Fatal(err)
	}
}

// A call's command as written still claims its shell, whose command the tracker
// redacted.
func TestClaimShellsMatchesRedactedCommand(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	calls := []Call{{Owner: "sub", ID: "c1", Command: "mysql -uroot -phunter2 shop", At: at}}
	procs := []Proc{
		{ProcNode: ProcNode{PID: 10, Kind: protocol.NodeShell}, Start: at, Command: "sleep 5"},
		{ProcNode: ProcNode{PID: 11, Kind: protocol.NodeShell}, Start: at.Add(2 * time.Second), Command: "mysql -uroot -p… shop"},
	}
	got := claimShells(calls, procs, map[int]string{})
	if owner, ok := got[11]; !ok || owner != "sub" || len(got) != 1 {
		t.Fatalf("claimed %v, want shell 11 for the call", got)
	}
}
