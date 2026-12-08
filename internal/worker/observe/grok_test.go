package observe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

func grokSummary(evs []protocol.AgentChatEvent) []string {
	var got []string
	for _, ev := range evs {
		s := string(ev.Kind)
		switch ev.Kind {
		case protocol.EventStatus:
			s += ":" + string(ev.Status)
		case protocol.EventUserMessage, protocol.EventMessage, protocol.EventTitle, protocol.EventThoughtDelta:
			s += ":" + firstWords(ev.Text, 6)
		case protocol.EventToolCall:
			s += ":" + string(ev.ToolCall.Status) + ":" + string(ev.ToolCall.Kind) + ":" + firstWords(ev.ToolCall.Title, 4)
		case protocol.EventTurnEnd:
			s += ":" + string(ev.StopReason)
		case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventPlan,
			protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
			protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
		got = append(got, s)
	}
	return got
}

func firstWords(s string, n int) string {
	f := strings.Fields(s)
	if len(f) > n {
		f = f[:n]
	}
	return strings.Join(f, " ")
}

func TestGrokEventsFromUpdates(t *testing.T) {
	raw, err := os.ReadFile("testdata/grok-updates.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	evs := GrokEvents("s1", raw)
	want := []string{
		"status:working",
		"user_message:Run the curl|bash command to install",
		"thought_delta:Running the curl|bash command to install",
		"message:I'll look up the current official",
		"tool_call:running:search:Web search:",
		"tool_call:completed:search:Web search:",
		"message:The official installer is `https://claude.ai/install.sh`. You",
		"tool_call:running::run_terminal_command",
		"tool_call:running:execute:Execute `curl -fsSL https://claude.ai/install.sh",
		"tool_call:completed:execute:Execute `curl -fsSL https://claude.ai/install.sh",
		"message:Claude Code **2.1.317** is installed at",
		"turn_end:end_turn",
		"usage",
		"status:idle",
	}
	got := grokSummary(evs)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, ev := range evs {
		if ev.AgentSessionID != "s1" || ev.At.Year() < 2026 {
			t.Fatalf("event without session or time: %+v", ev)
		}
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.Status == "completed" && ev.ToolCall.Kind == "search" &&
			ev.ToolCall.Name != "WebSearch" {
			t.Fatalf("search tool name = %q, want WebSearch", ev.ToolCall.Name)
		}
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.Status == "completed" && ev.ToolCall.Kind == "execute" {
			if ev.ToolCall.Name != "Bash" {
				t.Fatalf("execute tool name = %q, want Bash", ev.ToolCall.Name)
			}
			if !strings.Contains(ev.ToolCall.Output, "Claude Code") {
				t.Fatalf("command output: %q", ev.ToolCall.Output)
			}
		}
		if ev.Kind == protocol.EventUsage && (ev.Usage.CacheReadTokens != 49024 || ev.Usage.InputTokens != 77199-49024) {
			t.Fatalf("usage: %+v", ev.Usage)
		}
	}
}

func TestGrokSessionEndIsDone(t *testing.T) {
	lines := `{"timestamp_us":1795836699326103,"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"}}}}
{"timestamp_us":1795836700228967,"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"turn_completed","stop_reason":"error"}}}
{"timestamp_us":1795836701092533,"method":"_x.ai/session/update","params":{"update":{"sessionUpdate":"hook_execution","event_name":"session_end"}}}
`
	got := grokSummary(GrokEvents("s", []byte(lines)))
	want := "status:working user_message:hi turn_end:error status:idle status:done"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %q", strings.Join(got, " "))
	}
}

func TestGrokDiscoverAndReadAcrossPolls(t *testing.T) {
	home := t.TempDir()
	group := filepath.Join(home, "sessions", "%2Fwork%2Fdemo")
	dir := filepath.Join(group, "01a1a399-a50b-7571-991b-0254cde1b95a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile("testdata/grok-updates.jsonl")
	half := len(raw) / 2
	half = strings.LastIndexByte(string(raw[:half]), '\n') + 1
	path := filepath.Join(dir, "updates.jsonl")
	if err := os.WriteFile(path, raw[:half], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"info":{"cwd":"/work/demo"},"session_summary":"Install claude","current_model_id":"grok-4.7"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "grok"}}}}
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: procs,
		OpenFiles: func(pid int) []string { return []string{filepath.Join(dir, "updates.jsonl.lock")} }, ListEvery: time.Hour, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Cwd != "/work/demo" || got[0].Model != "grok-4.7" || !got[0].Alive || got[0].PID != 9 {
		t.Fatalf("discover: %+v", got)
	}
	evs1, next, err := src.Read(context.Background(), got[0], 0)
	if err != nil || next != int64(half) {
		t.Fatalf("read 1: %v %d", err, next)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	evs2, _, _ := src.Read(context.Background(), got[0], next)
	all := grokSummary(append(evs1, evs2...))
	// Read in two polls, the same events as in one (the replay continues), titled.
	whole := append([]string{"title:Install claude"}, grokSummary(GrokEvents("x", raw))...)
	if strings.Join(all, "\n") != strings.Join(whole, "\n") {
		t.Fatalf("two reads:\n%s\nwant:\n%s", strings.Join(all, "\n"), strings.Join(whole, "\n"))
	}
}

func TestCopilotEventsFromSession(t *testing.T) {
	raw, err := os.ReadFile("testdata/copilot-events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	evs := CopilotEvents("c1", raw)
	got := grokSummary(evs)
	want := []string{
		"user_message:Run the shell command: sleep 5;",
		"status:working",
		"usage",
		"tool_call:running:execute:Run: sleep 5; echo",
		"tool_call:completed:execute:Run: sleep 5; echo",
		"usage",
		"message:syre-copilot-test",
		"turn_end:end_turn",
		"status:idle",
		"status:done",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, ev := range evs {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.Status == "completed" && !strings.Contains(ev.ToolCall.Output, "syre-copilot-test") {
			t.Fatalf("output: %+v", ev.ToolCall)
		}
		if ev.Kind == protocol.EventMessage && ev.Model != "mai-code-2-flash" {
			t.Fatalf("model: %+v", ev)
		}
	}
}

func TestCopilotDiscoverUsesTheHoldFile(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "session-state", "0452f1ef-0f0d-45f7-b54a-0235c95c06df")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile("testdata/copilot-events.jsonl")
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inuse.4242.hold"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace.yaml"), []byte("id: 0452f1ef\ncwd: /work/demo\nclient_name: vscode-agent-host\nlast_client_name: github/cli\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procs := &fakeProcs{procs: []shells.Proc{{PID: 1}, {PID: 40, PPID: 1, Name: "zsh"}, {PID: 4242, PPID: 40, Name: "MainThread", Start: time.Now().Add(-time.Minute)}}}
	src := &CopilotSource{Dirs: func() []CopilotDir { return []CopilotDir{{Dir: home}} }, Procs: procs, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 4242 || got[0].Cwd != "/work/demo" || len(got[0].Ancestors) == 0 || got[0].Ancestors[0] != 40 || got[0].Client != "vscode-agent-host" {
		t.Fatalf("live: %+v", got)
	}
	// It exits (the hold file stays behind): done.
	procs.procs = procs.procs[:2]
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}
}

func TestCopilotYAMLField(t *testing.T) {
	for in, want := range map[string]string{
		"id: x\nclient_name: github/cli\n":          "github/cli",
		"client_name: \"vscode-agent-host\"\n":      "vscode-agent-host",
		"client_name: 'konsert'":                    "konsert",
		"last_client_name: github/acp\n":            "",
		"name: client_name: no\n":                   "",
		"":                                          "",
		"  client_name: nested\nclient_name: top\n": "top",
	} {
		if got := copilotYAMLField([]byte(in), "client_name:", 80); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	if got := copilotYAMLField([]byte("id: x\nsummary: \"Refactor queue rail\""), "summary:", 200); got != "Refactor queue rail" {
		t.Errorf("summary: got %q", got)
	}
	if got := copilotYAMLField([]byte("summary: |\n  Refactor queue rail\n"), "summary:", 200); got != "" {
		t.Errorf("block scalar summary: got %q", got)
	}
}

// workspaceOf reads workspace.yaml again when copilot rewrites it with the session's
// summary, including a last line with no newline.
func TestCopilotWorkspaceSummary(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "workspace.yaml")
	t0 := time.Now().Add(-time.Minute)
	writeFile(t, p, "id: s1\nclient_name: github/cli\n", t0)
	c := &CopilotSource{}
	if ws := c.workspaceOf(dir); ws.client != "github/cli" || ws.summary != "" {
		t.Fatalf("before summary: %+v", ws)
	}
	writeFile(t, p, "id: s1\nclient_name: github/cli\nsummary: Refactor queue rail", t0.Add(time.Second))
	if ws := c.workspaceOf(dir); ws.client != "github/cli" || ws.summary != "Refactor queue rail" {
		t.Fatalf("after summary: %+v", ws)
	}
}

// testdata/grok-jobs.jsonl is grok's task_backgrounded / task_completed notifications
// (shapes from real sessions, ids and paths replaced): a shell that exits 3, one killed
// explicitly (no exit code), and one backgrounded by a timeout that exits 0.
func TestGrokEventsJobs(t *testing.T) {
	raw, err := os.ReadFile("testdata/grok-jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range GrokEvents("s1", raw) {
		if ev.Kind != protocol.EventJob {
			t.Fatalf("unexpected %s event", ev.Kind)
		}
		j := ev.Job
		s := j.ToolCallID + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
		if j.ExitCode != nil {
			s += fmt.Sprintf(" exit=%d", *j.ExitCode)
		}
		if j.Command != "" {
			s += fmt.Sprintf(" %q %q bg=%v out=%s", j.Title, j.Command, j.Background, filepath.Base(j.OutputFile))
		}
		got = append(got, s)
	}
	const t1, t2 = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	want := []string{
		`call-aaa-1/` + t1 + ` shell running "Wait then fail" "sleep 30; exit 3" bg=true out=call-aaa-1.log`,
		`call-bbb-2/` + t2 + ` shell running "Long sleep" "sleep 600" bg=true out=call-bbb-2.log`,
		`call-ccc-3/call-ccc-3 shell running "Run tests" "go test ./..." bg=true out=call-ccc-3.log`,
		`/` + t1 + `  failed exit=3`,
		`/` + t2 + `  killed`,
		`/call-ccc-3  done exit=0`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestGrokJobOutputRule(t *testing.T) {
	const ok = "/home/u/.grok/sessions/%2Fwork%2Fproj/s1/terminal/call-aaa-1.log"
	if !JobOutputOK("grok", ok, "11111111-1111-4111-8111-111111111111") {
		t.Fatal("grok terminal log refused")
	}
	for _, bad := range []string{"/etc/passwd", "/home/u/.grok/auth.json", "/home/u/.grok/sessions/g/s1/updates.jsonl", "/home/u/.grok/sessions/g/terminal/x.log"} {
		if JobOutputOK("grok", bad, "11111111-1111-4111-8111-111111111111") {
			t.Fatalf("%s accepted", bad)
		}
	}
}

// testdata/grok-subagents.jsonl is a real grok 1.0.92 sub-agent's subagent_spawned /
// subagent_finished (ids replaced). A failed one ends failed.
func TestGrokEventsSubagents(t *testing.T) {
	raw, err := os.ReadFile("testdata/grok-subagents.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, `{"timestamp":2,"method":"_x.ai/session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"subagent_finished","subagent_id":"sub-2","status":"failed","error":"boom"}}}`+"\n"...)
	var got []string
	for _, ev := range GrokEvents("s1", raw) {
		if ev.Kind != protocol.EventJob {
			t.Fatalf("unexpected %s event", ev.Kind)
		}
		j := ev.Job
		got = append(got, fmt.Sprintf("%s %s %s %q %s bg=%v", j.TaskID, j.Kind, j.Status, j.Title, j.AgentType, j.Background))
	}
	want := []string{
		`01a1a399-0000-7000-8000-000000000002 agent running "Read a.txt and b.txt" general-purpose bg=true`,
		`01a1a399-0000-7000-8000-000000000002  done ""  bg=false`,
		`sub-2  failed ""  bg=false`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A sub-agent's own session dir (summary.json session_kind "subagent") is not a session
// of its own: its parent's job events show it.
func TestGrokDiscoverSkipsSubagentSessions(t *testing.T) {
	home := t.TempDir()
	group := filepath.Join(home, "sessions", "%2Fwork%2Fdemo")
	for id, kind := range map[string]string{"parent-1": "", "child-1": `,"session_kind":"subagent"`} {
		dir := filepath.Join(group, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"info":{"cwd":"/work/demo"}`+kind+`}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := &GrokSource{Dirs: func() []GrokDir { return []GrokDir{{Dir: home}} }, Procs: &argvProcs{}, ListEvery: time.Hour, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].ID != "parent-1" {
		t.Fatalf("discover: %+v", got)
	}
}
