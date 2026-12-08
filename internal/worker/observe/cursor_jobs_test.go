package observe

import (
	"bufio"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// loadCursorMessages reads a fixture of cursor-agent chat messages, one blob per line
// (captured from cursor-agent 2026.11.22 and sanitized).
func loadCursorMessages(t *testing.T, name string) []cursorMessage {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []cursorMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		var m cursorMessage
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %d: %v", n, err)
		}
		m.BlobID = "b" + strconv.Itoa(n)
		out = append(out, m)
	}
	return out
}

func TestCursorEventsJobs(t *testing.T) {
	evs := CursorEvents("sid", "", loadCursorMessages(t, "cursor-jobs.jsonl"), time.Date(2026, 11, 30, 1, 2, 0, 0, time.UTC))
	var got, prompts []string
	for _, ev := range evs {
		switch ev.Kind {
		case protocol.EventUserMessage:
			prompts = append(prompts, ev.Text)
		case protocol.EventToolCall:
			if ev.ToolCall.Status == "running" && ev.ToolCall.Name == "CallDynamicTool" {
				t.Errorf("a Task call through CallDynamicTool shows as %q", ev.ToolCall.Name)
			}
		case protocol.EventJob:
			j := ev.Job
			s := strings.ReplaceAll(j.ToolCallID, "\n", "|") + "/" + j.TaskID + " " + string(j.Kind) + " " + string(j.Status)
			if j.Title != "" {
				s += " title=" + j.Title
			}
			if j.Command != "" {
				s += " cmd=" + j.Command
			}
			if j.AgentType != "" {
				s += " type=" + j.AgentType
			}
			if j.Background {
				s += " bg"
			}
			if j.ExitCode != nil {
				s += fmt.Sprintf(" exit=%d", *j.ExitCode)
			}
			if j.OutputFile != "" {
				s += " out=" + j.OutputFile
			}
			got = append(got, s)
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
			protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation,
			protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
			protocol.EventSubagent, protocol.EventError, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
		}
	}
	want := []string{
		"call-1-composer_call_b|fc_1_1/ agent running title=Answer 3+3 no tools type=generalPurpose bg",
		"call-1-composer_call_a|fc_1_0/334754 shell running title=Background sleep 20 then exit 3 cmd=sleep 20; exit 3 bg out=/home/dev/.cursor/projects/work-demo/terminals/334754.txt",
		"call-1-composer_call_b|fc_1_1/d12a551e-2b11-49ae-bf2a-03481dab12b9  ",
		"/d12a551e-2b11-49ae-bf2a-03481dab12b9  done",
		"/334754  failed exit=3",
		"call-3-composer_call_d|fc_3_0/ agent running title=Compute 2+2 no tools type=generalPurpose",
		"call-3-composer_call_d|fc_3_0/138540be-2dd1-4ce8-b050-3f4ea2868f58  ",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("jobs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// cursor-agent's notifications are no prompts of the user's.
	if want := []string{"Run a background shell and a background sub-agent.", "Delegate 2+2 to a sub-agent."}; strings.Join(prompts, "|") != strings.Join(want, "|") {
		t.Fatalf("prompts: %q", prompts)
	}
}

func TestCursorResultJobFromTextAlone(t *testing.T) {
	text := "Background command started successfully.\nShell ID: 42\nPID: 7\nCommand: make watch\nOutput will be written to /home/dev/.cursor/projects/p/terminals/42.txt. Don't mention Shell ID to the user."
	p := cursorPart{Type: "tool-result", ToolCallID: "c1", ToolName: "Shell"}
	j := cursorResultJob(p, cursorToolUse{name: "Shell", args: []byte(`{"command":"make watch"}`)}, nil, text)
	if j == nil || j.TaskID != "42" || j.Kind != protocol.JobShell || j.OutputFile != "/home/dev/.cursor/projects/p/terminals/42.txt" || j.Command != "make watch" {
		t.Fatalf("job: %+v", j)
	}
	winText := "Background command started successfully.\r\nShell ID: 42\r\nPID: 7\r\nCommand: make watch\r\nOutput will be written to C:\\Users\\dev\\.cursor\\projects\\p\\terminals\\42.txt. Don't mention Shell ID to the user."
	if j := cursorResultJob(p, cursorToolUse{name: "Shell", args: []byte(`{"command":"make watch"}`)}, nil, winText); j == nil || j.OutputFile != `C:\Users\dev\.cursor\projects\p\terminals\42.txt` {
		t.Fatalf("windows text job: %+v", j)
	}
	winOpts := []byte(`{"cursor":{"highLevelToolCallResult":{"output":{"isBackground":true,"terminalsFolder":"C:\\Users\\dev\\.cursor\\projects\\p\\terminals","success":{"shellId":"42","command":"make watch"}}}}}`)
	if j := cursorResultJob(p, cursorToolUse{name: "Shell"}, winOpts, ""); j == nil || j.OutputFile != `C:\Users\dev\.cursor\projects\p\terminals\42.txt` {
		t.Fatalf("windows opts job: %+v", j)
	}
	if j := cursorResultJob(p, cursorToolUse{name: "Shell"}, nil, "Exit code: 0\n\nShell ID: 3"); j != nil {
		t.Fatalf("a foreground shell's result made a job: %+v", j)
	}
	// A background sub-agent that failed to start.
	p = cursorPart{Type: "tool-result", ToolCallID: "c2", ToolName: "Task", IsError: true}
	if j := cursorResultJob(p, cursorToolUse{name: "Task", args: []byte(`{"run_in_background":true}`)}, nil, "boom"); j == nil || j.Status != protocol.JobFailed {
		t.Fatalf("failed background agent: %+v", j)
	}
}

func TestCursorTerminalState(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	big := "---\npid: 1\nstatus: succeeded\n---\n" + strings.Repeat("line of output\n", 2000) + "\n---\nexit_code: 0\nelapsed_ms: 9\nended_at: 2026-11-30T01:01:13.462Z\n---\n"
	for _, tc := range []struct {
		path string
		want protocol.JobState
		exit int // -1: none
		ok   bool
	}{
		{filepath.Join("testdata", "cursor-terminal-running.txt"), protocol.JobRunning, -1, true},
		{filepath.Join("testdata", "cursor-terminal-failed.txt"), protocol.JobFailed, 2, true},
		{write("big.txt", big), protocol.JobDone, 0, true},
		{write("crlf.txt", "---\r\npid: 1\r\nstatus: failed\r\n---\r\nboom\r\n\r\n---\r\nexit_code: 2\r\n---\r\n"), protocol.JobFailed, 2, true},
		{write("killed.txt", "---\npid: 1\nstatus: killed\n---\npartial\n"), protocol.JobKilled, -1, true},
		{write("odd.txt", "---\nstatus: whatever\n---\n\n---\nexit_code: 5\n---\n"), protocol.JobFailed, 5, true},
		{write("garbage.txt", "hello"), "", -1, false},
		{filepath.Join(dir, "missing.txt"), "", -1, false},
	} {
		st, exit, ok := cursorTerminalState(tc.path)
		gotExit := -1
		if exit != nil {
			gotExit = *exit
		}
		if st != tc.want || gotExit != tc.exit || ok != tc.ok {
			t.Errorf("%s: %q exit %d ok %v, want %q exit %d ok %v", filepath.Base(tc.path), st, gotExit, ok, tc.want, tc.exit, tc.ok)
		}
	}
}

func TestGrokHostJobOutputRule(t *testing.T) {
	for _, tc := range []struct {
		path, task string
		ok         bool
	}{
		{"/home/dev/.grok/agent-host/projects/work-demo/terminals/334754.txt", "334754", true},
		{`C:\Users\dev\.cursor\projects\work-demo\terminals\334754.txt`, "334754", true},
		{`C:/Users/dev/.grok/agent-host/projects/work-demo/terminals/334754.txt`, "334754", true},
		{"/home/dev/.grok/agent-host/projects/work-demo/terminals/334754.txt", "1", false},
		{"/home/dev/.grok/agent-host/projects/work-demo/terminals/../../../.ssh/334754.txt", "334754", false},
		{`C:\Users\dev\.cursor\projects\work-demo\terminals\..\..\..\.ssh\334754.txt`, "334754", false},
		{"/home/dev/secret/334754.txt", "334754", false},
		{"relative/projects/p/terminals/1.txt", "1", false},
		{`C:projects\p\terminals\1.txt`, "1", false},
	} {
		// A drive-letter path is absolute only on Windows; elsewhere it is relative and refused.
		want := tc.ok && (runtime.GOOS == "windows" || !strings.Contains(tc.path, ":"))
		if got := JobOutputOK("grok", tc.path, tc.task); got != want {
			t.Errorf("%s (%s): %v, want %v", tc.path, tc.task, got, want)
		}
	}
	if !HasJobPoller("grok") || HasJobPoller("claude") {
		t.Fatal("grok registers a job poller, claude none")
	}
}
