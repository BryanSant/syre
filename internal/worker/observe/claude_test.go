package observe

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// testdata/claude_session.jsonl is a real claude 2.1 transcript with every text, path
// and tool payload replaced: one prompt, five tool calls (one Edit), a final answer,
// claude's turn markers, then two slash commands.
func readFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "claude_session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func kinds(evs []protocol.AgentChatEvent) map[protocol.ChatEventKind]int {
	m := map[protocol.ChatEventKind]int{}
	for _, ev := range evs {
		m[ev.Kind]++
	}
	return m
}

func TestClaudeEventsFixture(t *testing.T) {
	evs := ClaudeEvents("sid", readFixture(t))
	k := kinds(evs)
	if k[protocol.EventUserMessage] != 1 {
		t.Fatalf("user messages = %d, want 1 (slash commands are not prompts)", k[protocol.EventUserMessage])
	}
	if k[protocol.EventToolCall] != 10 {
		t.Fatalf("tool_call events = %d, want 10 (5 started, 5 finished)", k[protocol.EventToolCall])
	}
	if k[protocol.EventTurnEnd] != 1 {
		t.Fatalf("turn_end events = %d, want 1", k[protocol.EventTurnEnd])
	}
	if k[protocol.EventTitle] == 0 || k[protocol.EventUsage] == 0 || k[protocol.EventMessage] != 1 {
		t.Fatalf("kinds = %v", k)
	}

	var statuses []string
	var edit *protocol.AgentToolCall
	for _, ev := range evs {
		if ev.AgentSessionID != "sid" || ev.At.IsZero() {
			t.Fatalf("event without session id or time: %+v", ev)
		}
		switch ev.Kind {
		case protocol.EventStatus:
			statuses = append(statuses, string(ev.Status))
		case protocol.EventUserMessage:
			if ev.Text != "Run the unit tests and tell me what fails." {
				t.Fatalf("prompt = %q", ev.Text)
			}
		case protocol.EventToolCall:
			if ev.ToolCall.Name == "Edit" && ev.ToolCall.Status == "running" {
				edit = ev.ToolCall
			}
		case protocol.EventMessage:
			if ev.Model != "claude-fable-5-2" || !strings.HasPrefix(ev.Text, "All 12 tests pass") {
				t.Fatalf("message = %+v", ev)
			}
		case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventThoughtDelta,
			protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob,
			protocol.EventError, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
			protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	if got := strings.Join(statuses, ","); got != "working,idle" {
		t.Fatalf("statuses = %s, want working,idle", got)
	}
	if edit == nil || len(edit.Paths) != 1 || edit.Paths[0] != "/work/demo/main.go" || edit.Kind != "edit" {
		t.Fatalf("edit card = %+v", edit)
	}
	first := evs[0]
	if first.Kind != protocol.EventUserMessage {
		t.Fatalf("first event = %s, want the prompt", first.Kind)
	}
}

func TestClaudeEventsResultsAndInterrupt(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"fix it"},"uuid":"u1","timestamp":"2026-11-20T10:00:00Z"}`,
		`{"type":"assistant","message":{"id":"m1","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"false"}}]},"uuid":"a1","timestamp":"2026-11-20T10:00:01Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"exit 1","is_error":true}]},"uuid":"u2","timestamp":"2026-11-20T10:00:02Z"}`,
		`{"type":"assistant","message":{"id":"m2","model":"x","stop_reason":"end_turn","content":[{"type":"thinking","thinking":""}]},"uuid":"a2","timestamp":"2026-11-20T10:00:03Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]},"uuid":"u3","timestamp":"2026-11-20T10:00:04Z"}`,
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"sub-agent prompt"},"uuid":"u4","timestamp":"2026-11-20T10:00:05Z"}`,
		`not json`,
	}, "\n") + "\n"
	evs := ClaudeEvents("sid", []byte(lines))
	var got []string
	for _, ev := range evs {
		s := string(ev.Kind)
		switch ev.Kind {
		case protocol.EventStatus:
			s += ":" + string(ev.Status)
		case protocol.EventToolCall:
			s += ":" + ev.ToolCall.Name + ":" + string(ev.ToolCall.Status)
		case protocol.EventTurnEnd:
			s += ":" + string(ev.StopReason)
		case protocol.EventSessionReady, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent,
			protocol.EventJob, protocol.EventError, protocol.EventUserMessage, protocol.EventTitle,
			protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
		got = append(got, s)
	}
	want := "user_message,status:working,tool_call:Bash:running,tool_call:Bash:failed,usage,turn_end:cancelled,status:idle"
	// No usage in these records: the m1/m2 usage lines are absent.
	want = strings.Replace(want, "usage,", "", 1)
	if strings.Join(got, ",") != want {
		t.Fatalf("events:\n got %s\nwant %s", strings.Join(got, ","), want)
	}
}

// Tool output cut mid-character leaves a lone surrogate or a bad byte in the
// transcript: the record still counts, so the tool call does not stay running.
func TestClaudeEventsToleratesInvalidUTF8(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"assistant","message":{"id":"m1","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"cat log"}}]},"uuid":"a1","timestamp":"2026-11-20T10:00:01Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"emoji \ud83d cut` + "\xff" + `"}]},"uuid":"u1","timestamp":"2026-11-20T10:00:02Z"}`,
	}, "\n") + "\n"
	var last protocol.AgentToolCall
	for _, ev := range ClaudeEvents("sid", []byte(lines)) {
		if ev.Kind == protocol.EventToolCall {
			last = *ev.ToolCall
		}
	}
	if last.Status != protocol.ToolCompleted {
		t.Fatalf("tool call status = %q, want completed", last.Status)
	}
}

func TestReadRecordsCompleteLinesOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	long := `{"type":"x","pad":"` + strings.Repeat("a", 100) + `"}`
	content := "{\"a\":1}\n" + long + "\n{\"b\":2}\n{\"partial\":"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// A window smaller than the long line: it is skipped, the others are read once.
	var got []string
	off := int64(0)
	for range 10 {
		chunk, next, err := readRecords(path, off, 64)
		if err != nil {
			t.Fatal(err)
		}
		for line := range bytes.Lines(chunk) {
			got = append(got, strings.TrimSpace(string(line)))
		}
		if next == off {
			break
		}
		off = next
	}
	if strings.Join(got, "|") != `{"a":1}|{"b":2}` {
		t.Fatalf("records = %v", got)
	}
	if want := int64(len(content) - len(`{"partial":`)); off != want {
		t.Fatalf("offset = %d, want %d (the partial record is left)", off, want)
	}
}

type fakeProcs struct{ procs []shells.Proc }

func (f *fakeProcs) Snapshot() ([]shells.Proc, error) { return f.procs, nil }
func (f *fakeProcs) Details(*shells.Proc)             {}

func writeFile(t *testing.T, path, content string, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClaudeDiscoverLiveStatus(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-3 * time.Hour)
	started := time.Now().Add(-4 * time.Hour)
	// A live session idle for hours: listed for its pid file, whatever its mtime.
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "live.jsonl"), string(readFixture(t)), old)
	writeFile(t, filepath.Join(dir, "sessions", "4242.json"),
		`{"pid":4242,"sessionId":"live","cwd":"/work/demo","startedAt":`+strconv.FormatInt(started.UnixMilli(), 10)+
			`,"status":"waiting","waitingFor":"approve Bash","kind":"interactive"}`, time.Time{})
	// An old transcript with no process: history, not listed.
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "history.jsonl"), "{}\n", old)
	// A recent one whose process is gone: done.
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "ended.jsonl"), "{}\n", time.Time{})
	// A recent one in an account an older claude uses (no sessions/ dir): listed with no
	// live status, cwd from its records.
	olderDir := t.TempDir()
	writeFile(t, filepath.Join(olderDir, "projects", "-work-other", "recent.jsonl"),
		`{"type":"attachment","cwd":"/work/other"}`+"\n", time.Time{})
	// A sub-agent's transcript is part of its parent session.
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "live", "subagents", "agent-1.jsonl"), "{}\n", time.Time{})

	procs := &fakeProcs{procs: []shells.Proc{
		{PID: 4242, PPID: 100, Start: started.Add(-time.Second)},
		{PID: 100, PPID: 1},
	}}
	src := &ClaudeSource{Dirs: func() []ClaudeDir { return []ClaudeDir{{Account: "claude2", Dir: dir}, {Dir: olderDir}} },
		Procs: procs, ProcTTL: -1, ListEvery: -1}
	since := time.Now().Add(-time.Minute)

	found, err := src.Discover(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Session{}
	for _, s := range found {
		byID[s.ID] = s
	}
	if len(byID) != 3 {
		t.Fatalf("found %v, want live, ended and recent", byID)
	}
	if e := byID["ended"]; e.Status != protocol.ChatStatusDone {
		t.Fatalf("ended session = %+v", e)
	}
	live := byID["live"]
	if live.Status != protocol.ChatStatusAwaitingDecision || live.Waiting != "approve Bash" || live.PID != 4242 ||
		live.Cwd != "/work/demo" || live.Account != "claude2" || !live.Live() {
		t.Fatalf("live session = %+v", live)
	}
	if len(live.Ancestors) != 2 || live.Ancestors[0] != 100 || live.Ancestors[1] != 1 {
		t.Fatalf("ancestors = %v", live.Ancestors)
	}
	if r := byID["recent"]; r.Cwd != "/work/other" || r.Status != "" {
		t.Fatalf("recent session = %+v", r)
	}

	// The process exits (its file lingers): reported done once, then history.
	procs.procs = procs.procs[1:]
	found, _ = src.Discover(context.Background(), time.Now())
	if len(found) != 1 || found[0].ID != "live" || found[0].Status != protocol.ChatStatusDone || found[0].Live() {
		t.Fatalf("after exit: %+v", found)
	}
	found, _ = src.Discover(context.Background(), time.Now())
	if len(found) != 0 {
		t.Fatalf("after done: %+v", found)
	}

	// A new process with the same PID, started long after the session: not its process.
	procs.procs = append(procs.procs, shells.Proc{PID: 4242, PPID: 100, Start: time.Now()})
	found, _ = src.Discover(context.Background(), time.Now())
	if len(found) != 0 {
		t.Fatalf("reused pid: %+v", found)
	}
}

func TestClaudeSourceInRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects", "-work-demo", "s1.jsonl")
	fixture := readFixture(t)
	half := bytes.Index(fixture, []byte(`"stop_reason":"end_turn"`))
	half = bytes.LastIndexByte(fixture[:half], '\n') + 1
	writeFile(t, path, string(fixture[:half]), time.Time{})

	var updates []Update
	src := &ClaudeSource{Dirs: func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} }}
	reg := New(Config{Sources: []Source{src}, Grace: -1, Emit: func(u Update) { updates = append(updates, u) }})
	reg.Poll(context.Background())
	if len(updates) != 1 || kinds(updates[0].Events)[protocol.EventTurnEnd] != 0 {
		t.Fatalf("first poll: %+v", updates)
	}
	// The rest of the turn is appended: only the new records are reported.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(fixture[half:]); err != nil {
		t.Fatal(err)
	}
	f.Close()
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(path, future, future)
	reg.Poll(context.Background())
	if len(updates) != 2 {
		t.Fatalf("second poll: %d updates", len(updates))
	}
	k := kinds(updates[1].Events)
	if k[protocol.EventTurnEnd] != 1 || k[protocol.EventUserMessage] != 0 {
		t.Fatalf("second poll kinds = %v", k)
	}
}

// A task notification the CLI writes when a background job ends is a notice, never a
// prompt the user typed (SYR-377VA).
func TestClaudeEventsTaskNotification(t *testing.T) {
	long := strings.Repeat("x", 120)
	shell := `<task-notification>\n<task-id>b1</task-id>\n<tool-use-id>toolu_1</tool-use-id>\n<output-file>/var/tmp/b1.output</output-file>\n<status>completed</status>\n<summary>Background command \"sleep 1 &amp;&amp; ` + long + ` &gt; /dev/null\" completed (exit code 0)</summary>\n</task-notification>`
	agent := `<task-notification>\n<task-id>a1</task-id>\n<status>completed</status>\n<summary>Agent \"Survey code\" finished</summary>\n<result>long report</result>\n</task-notification>`
	bare := `<task-notification>\n<task-id>c1</task-id>\n<status>failed</status>\n</task-notification>`
	lines := strings.Join([]string{
		// Marked by its origin.
		`{"type":"user","origin":{"kind":"task-notification"},"message":{"role":"user","content":"` + shell + `"},"uuid":"u1","timestamp":"2026-11-20T10:00:00Z"}`,
		// The preamble some versions put first, with two notifications in one record.
		`{"type":"user","origin":{"kind":"task-notification"},"message":{"role":"user","content":"[SYSTEM NOTIFICATION - NOT USER INPUT]\nThis is an automated background-task event.\n` + agent + `\n` + bare + `"},"uuid":"u2","timestamp":"2026-11-20T10:00:01Z"}`,
		// An older record with no origin.
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + agent + `"}]},"uuid":"u3","timestamp":"2026-11-20T10:00:02Z"}`,
	}, "\n") + "\n"
	evs := ClaudeEvents("sid", []byte(lines))
	var notices []string
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventUserMessage:
			t.Fatalf("a task notification became a user message: %q", ev.Text)
		case protocol.EventNotice:
			notices = append(notices, ev.Text)
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventTitle,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	want := []string{
		`Background command "sleep 1 && ` + long[:69] + `…" completed (exit code 0)`,
		`Agent "Survey code" finished`,
		`Background task failed`,
		`Agent "Survey code" finished`,
	}
	if strings.Join(notices, "\n") != strings.Join(want, "\n") {
		t.Fatalf("notices:\n got %q\nwant %q", notices, want)
	}
	if k := kinds(evs); k[protocol.EventStatus] != 1 {
		t.Fatalf("want one status:working for the woken agent, got %v", k)
	}
}

// Background jobs as claude records them: a background Bash call (its result names the
// task id and output file, a notification ends it), an Agent call, a call moved to the
// background while it ran, TaskStop, and an agent that only waits on its own children
// (SYR-MVBMN).
func TestClaudeEventsJobs(t *testing.T) {
	note := func(task, tool, status, summary string) string {
		return `{"type":"user","origin":{"kind":"task-notification"},"message":{"role":"user","content":"<task-notification>\n<task-id>` + task +
			`</task-id>\n<tool-use-id>` + tool + `</tool-use-id>\n<status>` + status + `</status>\n<summary>` + summary + `</summary>\n</task-notification>"},"timestamp":"2026-11-20T10:01:00Z"}`
	}
	lines := strings.Join([]string{
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"tb","name":"Bash","input":{"command":"go test ./...","description":"Run the tests","run_in_background":true}}]},"timestamp":"2026-11-20T10:00:00Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tb","content":"Command running in background with ID: b1. Output is being written to: /private/var/tmp/claude-502/x/tasks/b1.output. You will be notified."}]},"toolUseResult":{"stdout":"","backgroundTaskId":"b1"},"timestamp":"2026-11-20T10:00:01Z"}`,
		`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"ta","name":"Agent","input":{"description":"Survey code","prompt":"look","subagent_type":"Explore","run_in_background":"true"}}]},"timestamp":"2026-11-20T10:00:02Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"ta","content":[{"type":"text","text":"Async agent launched successfully."}]}]},"toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"a9"},"timestamp":"2026-11-20T10:00:03Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tf","content":"Command running in background with ID: b2. Output is being written to: /tmp/claude-1/t/tasks/b2.output."}]},"toolUseResult":{"backgroundTaskId":"b2"},"timestamp":"2026-11-20T10:00:04Z"}`,
		`{"type":"assistant","message":{"id":"m3","content":[{"type":"tool_use","id":"ts","name":"TaskStop","input":{"task_id":"b2"}}]},"timestamp":"2026-11-20T10:00:05Z"}`,
		`{"type":"assistant","message":{"id":"m4","content":[{"type":"tool_use","id":"tx","name":"Bash","input":{"command":"ls"}}]},"timestamp":"2026-11-20T10:00:06Z"}`,
		note("a9", "ta", "completed", `Agent \"Survey code\" is waiting on its own background work`),
		note("b1", "tb", "failed", `Background command \"go test ./...\" failed with exit code 1`),
		note("a9", "ta", "completed", `Agent \"Survey code\" finished`),
		note("m1", "", "completed", `Monitor event: \"tick\"`),
	}, "\n") + "\n"
	var got []string
	for _, ev := range ClaudeEvents("sid", []byte(lines)) {
		if ev.Kind != protocol.EventJob {
			continue
		}
		j := ev.Job
		s := j.ToolCallID + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
		if j.ExitCode != nil {
			s += fmt.Sprintf(" exit=%d", *j.ExitCode)
		}
		if j.OutputFile != "" {
			s += " out=" + j.OutputFile
		}
		if j.Title != "" || j.Command != "" || j.AgentType != "" {
			s += fmt.Sprintf(" %q %q %q bg=%v", j.Title, j.Command, j.AgentType, j.Background)
		}
		got = append(got, s)
	}
	want := []string{
		`tb/ shell running "Run the tests" "go test ./..." "" bg=true`,
		`tb/b1   out=/private/var/tmp/claude-502/x/tasks/b1.output`,
		`ta/ agent running "Survey code" "" "Explore" bg=true`,
		`ta/a9 agent running`,
		`tf/b2   out=/tmp/claude-1/t/tasks/b2.output`,
		`/b2  killed`,
		`ta/a9  `,
		`tb/b1  failed exit=1`,
		`ta/a9  done`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A tool_result read in a later Read than its tool_use keeps the call's name and fields,
// and an unmatched result leaves Name empty rather than emitting "tool" (SYR-CR4RZ).
func TestClaudeReadKeepsToolNameAcrossReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	part1 := strings.Join([]string{
		`{"type":"assistant","message":{"id":"m1","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"false","description":"Fail loudly"}}]},"uuid":"a1","timestamp":"2026-11-20T10:00:00Z"}`,
		`{"type":"assistant","message":{"id":"m2","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"/work/a.go"}}]},"uuid":"a2","timestamp":"2026-11-20T10:00:01Z"}`,
	}, "\n") + "\n"
	writeFile(t, path, part1, time.Time{})

	src := &ClaudeSource{}
	s := Session{Agent: "claude", ID: "s1", Path: path}
	evs1, off1, err := src.Read(context.Background(), s, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs1) == 0 || off1 != int64(len(part1)) {
		t.Fatalf("first read: %d events, off=%d", len(evs1), off1)
	}

	part2 := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"Exit code 2\nboom"}]},"uuid":"u1","timestamp":"2026-11-20T10:00:02Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"package main"}]},"uuid":"u2","timestamp":"2026-11-20T10:00:03Z"}`,
	}, "\n") + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(part2); err != nil {
		t.Fatal(err)
	}
	f.Close()

	evs2, _, err := src.Read(context.Background(), s, off1)
	if err != nil {
		t.Fatal(err)
	}
	t1 := lastToolCall(evs2, "t1")
	if t1 == nil || t1.Name != "Bash" || t1.Kind != "execute" || t1.Status != "failed" || t1.ExitCode == nil || *t1.ExitCode != 2 {
		t.Fatalf("t1 across reads = %+v", t1)
	}
	t2 := lastToolCall(evs2, "t2")
	if t2 == nil || t2.Name != "Read" || t2.Kind != "read" || t2.Status != "completed" || len(t2.Paths) != 1 || t2.Paths[0] != "/work/a.go" {
		t.Fatalf("t2 across reads = %+v", t2)
	}

	// After a restart (fresh ClaudeSource reading from off1), the unmatched result leaves
	// Name empty instead of overwriting the card with "tool", and still parses exit code.
	cold := &ClaudeSource{}
	evsCold, _, err := cold.Read(context.Background(), s, off1)
	if err != nil {
		t.Fatal(err)
	}
	c1 := lastToolCall(evsCold, "t1")
	if c1 == nil || c1.Name != "" || c1.Status != "failed" || c1.ExitCode == nil || *c1.ExitCode != 2 {
		t.Fatalf("cold t1 = %+v", c1)
	}
	c2 := lastToolCall(evsCold, "t2")
	if c2 == nil || c2.Name != "" || c2.Status != "completed" || c2.Output != "package main" {
		t.Fatalf("cold t2 = %+v", c2)
	}
}

func TestClaudeReadPNGImageRef(t *testing.T) {
	path := filepath.Join(t.TempDir(), "img.jsonl")
	lines := strings.Join([]string{
		`{"type":"assistant","message":{"id":"m1","model":"x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/work/repo/shot.png"}}]},"uuid":"a1","timestamp":"2026-11-20T10:00:00Z"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]},"uuid":"u1","timestamp":"2026-11-20T10:00:01Z"}`,
	}, "\n") + "\n"
	writeFile(t, path, lines, time.Time{})

	src := &ClaudeSource{}
	evs, _, err := src.Read(context.Background(), Session{Agent: "claude", ID: "img", Path: path}, 0)
	if err != nil {
		t.Fatal(err)
	}
	tc := lastToolCall(evs, "t1")
	if tc == nil || tc.Name != "Read" || tc.Output != "" {
		t.Fatalf("Read PNG tool call = %+v", tc)
	}
	if len(tc.Images) != 1 || tc.Images[0].Path != "/work/repo/shot.png" || tc.Images[0].MediaType != "image/png" || len(tc.Images[0].Data) != 0 {
		t.Fatalf("Read PNG images = %+v", tc.Images)
	}
}

// A name the user gives the session (/rename writes a custom-title record) is its title,
// as claude's own ai-title is.
func TestClaudeCustomTitle(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"ai-title","aiTitle":"Investigate queue rail","sessionId":"s","timestamp":"2026-11-20T10:00:00Z"}`,
		`{"type":"custom-title","customTitle":"Ship the queue rail","sessionId":"s","timestamp":"2026-11-20T10:00:05Z"}`,
		`{"type":"custom-title","customTitle":"","sessionId":"s","timestamp":"2026-11-20T10:00:06Z"}`,
	}, "\n") + "\n"
	var titles []string
	for _, ev := range ClaudeEvents("s", []byte(lines)) {
		if ev.Kind == protocol.EventTitle {
			titles = append(titles, ev.Text)
		}
	}
	if strings.Join(titles, "|") != "Investigate queue rail|Ship the queue rail" {
		t.Fatalf("titles = %q", titles)
	}
}

// TestClaudeContinuedIn: claude moving a conversation to a background session ends the
// old transcript with a continued-in record naming the new session.
func TestClaudeContinuedIn(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"continued-in","timestamp":"2026-12-08T16:36:06.698Z","sessionId":"old","continuedInSessionId":"new"}`,
		`{"type":"continued-in","timestamp":"2026-12-08T16:36:07Z","sessionId":"old","continuedInSessionId":"old"}`,
		`{"type":"continued-in","timestamp":"2026-12-08T16:36:08Z","sessionId":"old"}`,
	}, "\n") + "\n"
	var got []string
	for _, ev := range ClaudeEvents("old", []byte(lines)) {
		if ev.Kind == protocol.EventContinued {
			got = append(got, ev.ContinuedIn+"@"+ev.At.Format(time.RFC3339))
		}
	}
	if strings.Join(got, "|") != "new@2026-12-08T16:36:06Z" {
		t.Fatalf("continued = %q", got)
	}
}

func TestClaudeDiscoverLiveSessionBeforeTranscriptExists(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	pidFile := filepath.Join(dir, "sessions", "4242.json")
	writeFile(t, pidFile, fmt.Sprintf(`{"pid":4242,"sessionId":"fresh-after-clear","cwd":"/work/demo","startedAt":%d,"status":"idle"}`, now.UnixMilli()), now)

	procs := &fakeProcs{procs: []shells.Proc{{PID: 4242, Name: "claude", Start: now.Add(-time.Second)}}}
	src := &ClaudeSource{
		Dirs:      func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} },
		Procs:     procs,
		ProcTTL:   -1,
		ListEvery: -1,
	}

	// 1. Live pid file with no .jsonl yet (e.g. immediately after /clear) is discovered as live idle.
	found, err := src.Discover(context.Background(), now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != "fresh-after-clear" || found[0].Path != "" || !found[0].Live() || found[0].Status != protocol.ChatStatusIdle {
		t.Fatalf("discover before transcript = %+v", found)
	}
	if evs, next, err := src.Read(context.Background(), found[0], 0); err != nil || len(evs) != 0 || next != 0 {
		t.Fatalf("read transcript-less session = evs=%v next=%d err=%v", evs, next, err)
	}

	// 2. Another /clear swaps sessionId before any transcript was written: old one transitions to done, new one is live.
	writeFile(t, pidFile, fmt.Sprintf(`{"pid":4242,"sessionId":"second-clear","cwd":"/work/demo","startedAt":%d,"status":"idle"}`, now.Add(time.Second).UnixMilli()), now.Add(time.Second))
	found, err = src.Discover(context.Background(), now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Session{}
	for _, s := range found {
		byID[s.ID] = s
	}
	if byID["fresh-after-clear"].Status != protocol.ChatStatusDone {
		t.Fatalf("old cleared session = %+v, want done", byID["fresh-after-clear"])
	}
	if !byID["second-clear"].Live() || byID["second-clear"].Status != protocol.ChatStatusIdle {
		t.Fatalf("new cleared session = %+v, want live idle", byID["second-clear"])
	}
}

// Through the registry: a claude session with no transcript yet is reported live with
// nothing read; cleared again before its first prompt, it is reported done once and then
// forgotten, and its successor is reported live.
func TestRegistryTranscriptlessClaudeSession(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	pidFile := filepath.Join(dir, "sessions", "4242.json")
	writeFile(t, pidFile, fmt.Sprintf(`{"pid":4242,"sessionId":"first","cwd":"/work/demo","startedAt":%d,"status":"idle"}`, now.UnixMilli()), now)
	src := &ClaudeSource{
		Dirs:      func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} },
		Procs:     &fakeProcs{procs: []shells.Proc{{PID: 4242, Name: "claude", Start: now.Add(-time.Second)}}},
		ProcTTL:   -1,
		ListEvery: -1,
	}
	var updates []Update
	reg := New(Config{Sources: []Source{src}, Grace: -1, Emit: func(u Update) { updates = append(updates, u) }})

	reg.Poll(context.Background())
	if len(updates) != 1 || updates[0].Session.ID != "first" || !updates[0].Session.Live() || len(updates[0].Events) != 0 {
		t.Fatalf("first poll: %+v", updates)
	}
	tracking := func(key string) bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		_, ok := reg.sessions[key]
		return ok
	}
	if !tracking("claude//first") {
		t.Fatal("the live transcript-less session is not tracked")
	}

	writeFile(t, pidFile, fmt.Sprintf(`{"pid":4242,"sessionId":"second","cwd":"/work/demo","startedAt":%d,"status":"idle"}`, now.UnixMilli()), now.Add(time.Second))
	reg.Poll(context.Background())
	got := map[string]Session{}
	for _, u := range updates[1:] {
		got[u.Session.ID] = u.Session
	}
	if len(updates) != 3 || got["first"].Status != protocol.ChatStatusDone || !got["second"].Live() {
		t.Fatalf("after /clear: %+v", updates[1:])
	}
	if tracking("claude//first") {
		t.Fatal("the ended transcript-less session is still tracked")
	}

	reg.Poll(context.Background())
	if len(updates) != 3 {
		t.Fatalf("unchanged poll reported: %+v", updates[3:])
	}
}

// A parked interactive Claude session's PID file carries parkedJobId pointing at the
// background session's jobId; Discover resolves it directly into Session.ContinuedIn.
func TestClaudeParkedJobIDResolvesContinuedIn(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "old-sess.jsonl"), `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n", now)
	writeFile(t, filepath.Join(dir, "projects", "-work-demo", "7b7493f1-full-uuid.jsonl"), `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n", now)
	writeFile(t, filepath.Join(dir, "sessions", "4242.json"),
		fmt.Sprintf(`{"pid":4242,"sessionId":"old-sess","cwd":"/work/demo","startedAt":%d,"status":"idle","parkedJobId":"7b7493f1"}`, now.UnixMilli()), now)
	writeFile(t, filepath.Join(dir, "sessions", "5000.json"),
		fmt.Sprintf(`{"pid":5000,"sessionId":"7b7493f1-full-uuid","cwd":"/work/demo","startedAt":%d,"status":"busy","jobId":"7b7493f1"}`, now.UnixMilli()), now)

	src := &ClaudeSource{
		Dirs: func() []ClaudeDir { return []ClaudeDir{{Dir: dir}} },
		Procs: &fakeProcs{procs: []shells.Proc{
			{PID: 4242, Name: "claude", Start: now.Add(-time.Hour)},
			{PID: 5000, Name: "claude", Start: now.Add(-time.Minute)},
		}},
		ProcTTL:   -1,
		ListEvery: -1,
	}
	found, err := src.Discover(context.Background(), now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Session{}
	for _, s := range found {
		byID[s.ID] = s
	}
	if byID["old-sess"].ContinuedIn != "7b7493f1-full-uuid" {
		t.Fatalf("old-sess.ContinuedIn = %q, want 7b7493f1-full-uuid", byID["old-sess"].ContinuedIn)
	}
	if byID["7b7493f1-full-uuid"].ContinuedIn != "" {
		t.Fatalf("new session ContinuedIn = %q, want empty", byID["7b7493f1-full-uuid"].ContinuedIn)
	}
}
