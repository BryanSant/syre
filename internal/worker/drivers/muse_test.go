package drivers

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// testdata/muse/session.jsonl is a Muse Code 1.4.25 session log, sanitized: the records of a
// real one-prompt run ("Reply with the single word ok"), then a second turn whose tool
// calls and results were written by hand from the field names of muse's own `muse trace`
// projector (no tool-running session was captured, by rule).

func museFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "muse", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// installMuseSession writes the fixture as the log of the oneshot task's session (named by
// the driver) under a temporary XDG_DATA_HOME and returns the driver.
func installMuseSession(t *testing.T, taskID string) *MuseDriver {
	t.Helper()
	data := t.TempDir()
	d := &MuseDriver{}
	d.BuildCommand(LaunchOptions{TaskID: taskID, Prompt: "x", Mode: protocol.TaskModeOneshot, Env: []string{"XDG_DATA_HOME=" + data}})
	dir := filepath.Join(data, "muse", "sessions", "2026", "11", "30", d.sessionFor(taskID))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), museFixture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

func runMuseWatch(t *testing.T, d *MuseDriver, taskID, workdir string) []TelemetryEvent {
	t.Helper()
	lines := make(chan string)
	close(lines)
	var events []TelemetryEvent
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.WatchTelemetry(ctx, WatchOptions{TaskID: taskID, Workdir: workdir, OutputLines: lines}, func(ev TelemetryEvent) {
		events = append(events, ev)
	})
	return events
}

func TestMuseArgv(t *testing.T) {
	d := &MuseDriver{}
	full := d.BuildCommand(LaunchOptions{TaskID: "a", Prompt: "fix it", Model: "muse-spark-1.3", Mode: protocol.TaskModeOneshot, PermissionMode: protocol.PermissionFullAccess})
	if want := []string{"exec", "--yolo", "--model", "muse-spark-1.3", "--session-id", d.sessionFor("a"), "--", "fix it"}; !slices.Equal(full.Args, want) {
		t.Fatalf("oneshot argv = %q, want %q", full.Args, want)
	}
	dash := d.BuildCommand(LaunchOptions{TaskID: "d", Prompt: "-rf is a prompt", Mode: protocol.TaskModeOneshot})
	if i := slices.Index(dash.Args, "--"); i < 0 || dash.Args[i+1] != "-rf is a prompt" {
		t.Fatalf("a prompt starting with - must follow --: %q", dash.Args)
	}
	// The TUI rejects --session-id ("unexpected argument"), so an interactive task has none.
	inter := d.BuildCommand(LaunchOptions{TaskID: "b", Prompt: "fix it", Mode: protocol.TaskModeInteractive, PermissionMode: protocol.PermissionSandboxed})
	if want := []string{"--", "fix it"}; !slices.Equal(inter.Args, want) {
		t.Fatalf("interactive argv = %q, want %q", inter.Args, want)
	}
	if d.sessionFor("b") != "" {
		t.Fatalf("an interactive task has no session id up front: %q", d.sessionFor("b"))
	}
	empty := d.BuildCommand(LaunchOptions{TaskID: "c", Mode: protocol.TaskModeInteractive, PermissionMode: protocol.PermissionSandboxed})
	if len(empty.Args) != 0 {
		t.Fatalf("empty interactive launch must have no args: %q", empty.Args)
	}
	if d.sessionFor("a") == "" || d.sessionFor("a") == d.sessionFor("d") {
		t.Fatalf("expected distinct session ids per oneshot launch")
	}
	_ = d.ExtractSummary(context.Background(), SummaryOptions{TaskID: "a"})
	if d.sessionFor("a") != "" {
		t.Fatal("task state not cleared after the task finished")
	}
}

func TestMuseOneshotFixture(t *testing.T) {
	d := installMuseSession(t, "one")
	events := runMuseWatch(t, d, "one", "")
	want := []string{"usage", "milestone", "file_edit", "tool_call", "tool_call", "file_edit", "waiting_input", "usage", "milestone"}
	if !slices.Equal(kinds(events), want) {
		t.Fatalf("event kinds = %v, want %v: %+v", kinds(events), want, events)
	}
	u := events[0]
	if u.Meta["provider"] != "muse" || u.Meta["model"] != "muse-spark-1.3" || u.Meta["input_tokens"] != int64(31671) || u.Meta["output_tokens"] != int64(22) {
		t.Fatalf("unexpected usage event: %+v", u)
	}
	if events[1].Message != "Turn completed in 3.5s" {
		t.Fatalf("milestone = %q", events[1].Message)
	}
	for i, msg := range map[int]string{2: "write_file: /work/proj/ok.txt", 3: "Run: ls -la", 4: "Read: /work/proj/ok.txt", 5: "apply_patch: /work/proj/a.go", 6: "Which file?"} {
		if events[i].Message != msg {
			t.Errorf("event %d message = %q, want %q", i, events[i].Message, msg)
		}
	}
	if events[7].Meta["cached_input_tokens"] != int64(31000) {
		t.Fatalf("second usage: %+v", events[7])
	}
	// No waiting_input for a oneshot task's own turn end.
	if got := d.ExtractSummary(context.Background(), SummaryOptions{TaskID: "one"}); got != "DONE" {
		t.Fatalf("summary = %q, want DONE (the last assistant message)", got)
	}
}

func TestMuseInteractiveAdoptsItsOwnSession(t *testing.T) {
	data := t.TempDir()
	env := []string{"XDG_DATA_HOME=" + data}
	work := t.TempDir()
	d := &MuseDriver{}
	d.BuildCommand(LaunchOptions{TaskID: "tui", Mode: protocol.TaskModeInteractive, Workdir: work, Env: env})

	write := func(id, workspace string, age time.Duration) {
		dir := filepath.Join(data, "muse", "sessions", "2026", "11", "30", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		log := []byte(`{"payload_type":"runtime.session.metadata","payload":{"kind":"metadata","record":{"workspace_root":` + strconv.Quote(workspace) + `}}}` + "\n")
		p := filepath.Join(dir, "session.jsonl")
		if err := os.WriteFile(p, append(log, museFixture(t)...), 0o600); err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(dir, ".session.lock")
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		_ = os.Chtimes(lock, when, when)
		_ = os.Chtimes(p, when, when)
	}
	write("old-session", work, time.Hour) // before the task started
	write("other-dir", t.TempDir(), 0)    // another workspace
	write("mine", work, 0)                // the one
	write("2nd-in-same-dir", work, 0)     // a second session in the same dir: not adopted twice
	d.BuildCommand(LaunchOptions{TaskID: "tui2", Mode: protocol.TaskModeInteractive, Workdir: work, Env: env})
	// The first task takes the first match in listing order; the second must not take it too.
	events := runMuseWatch(t, d, "tui", work)
	first := d.sessionFor("tui")
	if first == "" || first == "old-session" || first == "other-dir" {
		t.Fatalf("adopted %q", first)
	}
	_ = runMuseWatch(t, d, "tui2", work)
	if second := d.sessionFor("tui2"); second == first {
		t.Fatalf("both tasks adopted %q", first)
	}
	// The TUI is idle at its prompt after a turn ends.
	found := false
	for _, e := range events {
		if e.Kind == "waiting_input" && e.Message == "muse is waiting for your next prompt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no waiting_input after the turn end: %+v", events)
	}
}

func TestMuseWatchIgnoresOtherSessions(t *testing.T) {
	d := &MuseDriver{}
	d.BuildCommand(LaunchOptions{TaskID: "x", Mode: protocol.TaskModeOneshot, Env: []string{"XDG_DATA_HOME=" + t.TempDir()}})
	if ev := runMuseWatch(t, d, "x", ""); len(ev) != 0 {
		t.Fatalf("events without a session log: %+v", ev)
	}
	if ev := runMuseWatch(t, d, "unknown-task", ""); len(ev) != 0 {
		t.Fatalf("events for an unknown task: %+v", ev)
	}
}

func TestMuseSummaryFallbacks(t *testing.T) {
	d := &MuseDriver{}
	d.BuildCommand(LaunchOptions{TaskID: "h", Mode: protocol.TaskModeOneshot, Env: []string{"XDG_DATA_HOME=" + t.TempDir()}})
	ring := []byte("muse: workspace root: /w\r\necho: hi there\r\n")
	if got := d.ExtractSummary(context.Background(), SummaryOptions{TaskID: "h", RingSnapshot: func() []byte { return ring }}); got != "muse: workspace root: /w\necho: hi there" {
		t.Fatalf("headless fallback summary = %q", got)
	}
	d.BuildCommand(LaunchOptions{TaskID: "i", Mode: protocol.TaskModeInteractive})
	if got := d.ExtractSummary(context.Background(), SummaryOptions{TaskID: "i", ExitCode: 3, RingSnapshot: func() []byte { return ring }}); got != "muse exited with code 3" {
		t.Fatalf("interactive summary = %q", got)
	}
}

func TestMuseToolEvent(t *testing.T) {
	cases := []struct {
		raw  string
		args map[string]any
		kind string
		msg  string
	}{
		{"mcp__syre__ask_user", nil, "tool_call", "ask_user"},
		{"delete_file", map[string]any{"path": "/a/b"}, "file_edit", "delete_file: /a/b"},
		{"shell", map[string]any{"command": "go test"}, "tool_call", "Run: go test"},
		{"read_file", nil, "tool_call", "read_file"},
	}
	for _, c := range cases {
		ev := museToolEvent(c.raw, c.args)
		if ev.Kind != c.kind || ev.Message != c.msg {
			t.Errorf("%s: %+v, want %s %q", c.raw, ev, c.kind, c.msg)
		}
	}
}

func TestMuseApprovalAndUserInputTelemetry(t *testing.T) {
	d := &MuseDriver{}
	task := &museTask{interactive: true}
	var got []TelemetryEvent
	emit := func(ev TelemetryEvent) { got = append(got, ev) }

	// Automated review that approves must not emit waiting_input.
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","pending_action_id":"a1","tool_name":"bash","presentation_phase":"automated_reviewing"}}}`), emit)
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"automated_review_completed","pending_action_id":"a1","status":"approved"}}}`), emit)
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"decision_applied","pending_action_id":"a1"}}}`), emit)
	if len(got) != 0 {
		t.Fatalf("auto-approved emitted %+v", got)
	}

	// Automated review that escalates emits waiting_input naming the tool.
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","pending_action_id":"a2","tool_name":"bash","presentation_phase":"automated_reviewing"}}}`), emit)
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"automated_review_completed","pending_action_id":"a2","status":"escalated"}}}`), emit)
	// Direct human_pending request emits waiting_input immediately.
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","pending_action_id":"a3","tool_name":"write_file","presentation_phase":"human_pending"}}}`), emit)
	// User input prompt emits waiting_input.
	d.parseLine(task, []byte(`{"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"user_input_prompt_requested"}}}`), emit)

	want := []string{"muse needs approval for bash", "muse needs approval for write_file", "muse is asking a question"}
	if len(got) != len(want) {
		t.Fatalf("got %d events: %+v", len(got), got)
	}
	for i, w := range want {
		if got[i].Kind != "waiting_input" || got[i].Message != w {
			t.Errorf("event[%d] = %+v, want waiting_input %q", i, got[i], w)
		}
	}
}
