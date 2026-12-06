package observe

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/shells"
)

// testdata/muse/session.jsonl is a Muse Code 1.4.25 session log, sanitized (ids and paths
// replaced): the records of a real one-prompt run ("Reply with the single word ok"), then a
// second turn whose tool calls and results were written by hand from the field names of
// muse's own `muse trace` projector (no tool-running session was captured).

func TestMuseEventsFromSession(t *testing.T) {
	raw, err := os.ReadFile("testdata/muse/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	evs := MuseEvents("m1", raw)
	got := grokSummary(evs)
	want := []string{
		"user_message:Reply with the single word ok.",
		"status:working",
		"message:ok",
		"usage",
		"turn_end:end_turn",
		"status:idle",
		"user_message:Create ok.txt containing OK, run ls,",
		"status:working",
		"tool_call:running:edit:Edit: /work/proj/ok.txt",
		"tool_call:running:execute:Run: ls -la",
		"tool_call:running:read:Read: /work/proj/ok.txt",
		"tool_call:running:edit:Edit: /work/proj/a.go",
		"tool_call:running:other:request_user_input",
		"tool_call:completed:edit:Edit: /work/proj/ok.txt",
		"tool_call:completed:execute:Run: ls -la",
		"tool_call:completed:read:Read: /work/proj/ok.txt",
		"tool_call:completed:edit:Edit: /work/proj/a.go",
		"message:DONE",
		"usage",
		// A call without a result (a question) is completed by the turn's end.
		"tool_call:completed:other:request_user_input",
		"turn_end:end_turn",
		"status:idle",
		"status:done",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var usages []*protocol.AgentTokenUsage
	for _, ev := range evs {
		if ev.AgentSessionID != "m1" || ev.At.Year() < 2026 {
			t.Fatalf("event without session or time: %+v", ev)
		}
		// The session's model at the start, the one a response reported after it.
		if ev.Kind == protocol.EventMessage && ev.Text == "DONE" && ev.Model != "muse-spark-1.3" {
			t.Fatalf("model: %+v", ev)
		}
		if ev.Kind == protocol.EventUsage {
			usages = append(usages, ev.Usage)
		}
		if ev.Kind == protocol.EventToolCall && ev.ToolCall.Status == "completed" && ev.ToolCall.ID == "call-2" &&
			!strings.Contains(ev.ToolCall.Output, "ok.txt") {
			t.Fatalf("shell output: %+v", ev.ToolCall)
		}
	}
	// Input tokens are what was not read from the cache.
	if len(usages) != 2 || usages[0].InputTokens != 31671 || usages[0].OutputTokens != 22 ||
		usages[1].InputTokens != 1000 || usages[1].CacheReadTokens != 31000 {
		t.Fatalf("usage: %+v", usages)
	}
}

func TestMuseCancelledRunFailsItsOpenTools(t *testing.T) {
	lines := `{"recorded_at":1796024727000000,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"started","prompt":"go"}}}
{"recorded_at":1796024727100000,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"assistant_tool_calls_committed","tool_calls":[{"name":"bash","args":{"command":"sleep 99"},"call_id":"c1"}]}}}
{"recorded_at":1796024727200000,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"terminal","terminal":"cancelled"}}}
`
	got := strings.Join(grokSummary(MuseEvents("s", []byte(lines))), " ")
	want := "user_message:go status:working tool_call:running:execute:Run: sleep 99 tool_call:failed:execute:Run: sleep 99 turn_end:cancelled status:idle"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestMuseDiscoverAndReadAcrossPolls(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "sessions", "2026", "11", "30", "0a1b2c3d-1111-7222-8333-444455556666")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile("testdata/muse/session.jsonl")
	half := strings.LastIndexByte(string(raw[:len(raw)/2]), '\n') + 1
	path := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(path, raw[:half], 0o644); err != nil {
		t.Fatal(err)
	}
	procs := &argvProcs{fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 9, PPID: 1, Name: "muse-bin-1.4.25"}}}}
	src := &MuseSource{Dirs: func() []MuseDir { return []MuseDir{{Dir: data}} }, Procs: procs,
		OpenFiles: func(int) []string { return []string{filepath.Join(dir, ".session.lock")} }, ListEvery: time.Hour, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Cwd != "/work/proj" || got[0].Model != "muse-spark-1.3-contributor" || !got[0].Alive || got[0].PID != 9 ||
		got[0].ID != "0a1b2c3d-1111-7222-8333-444455556666" {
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
	// Read in two polls, the same events as in one (open calls carry across).
	whole := grokSummary(MuseEvents("x", raw))
	if strings.Join(all, "\n") != strings.Join(whole, "\n") {
		t.Fatalf("two reads:\n%s\nwant:\n%s", strings.Join(all, "\n"), strings.Join(whole, "\n"))
	}
	// Its muse exits: done.
	procs.procs = nil
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive || got[0].Status != protocol.ChatStatusDone {
		t.Fatalf("after exit: %+v", got)
	}
}

func TestMuseProcessMatching(t *testing.T) {
	for name, want := range map[string]bool{"muse": true, "muse-bin-1.4.25-R9361.1": true, "muse-bin-1.4.25": true, "museum": false, "mused": false, "bash": false} {
		if got := isMuseName(name); got != want {
			t.Errorf("isMuseName(%q) = %v, want %v", name, got, want)
		}
	}
	// Syre's own muse chat (muse acp) is a server, never matched to a session by cwd.
	data := t.TempDir()
	dir := filepath.Join(data, "sessions", "2026", "11", "30", "sess-a")
	raw, _ := os.ReadFile("testdata/muse/session.jsonl")
	writeFile(t, filepath.Join(dir, "session.jsonl"), string(raw), time.Now())
	procs := &argvProcs{
		fakeProcs: fakeProcs{procs: []shells.Proc{{PID: 20, PPID: 1, Name: "muse-bin-1.4.25"}}},
		argv:      map[int][]string{20: {"muse", "acp"}},
	}
	src := &MuseSource{Dirs: func() []MuseDir { return []MuseDir{{Dir: data}} }, Procs: procs,
		Cwd: func(int) string { return "/work/proj" }, ProcTTL: -1}
	got, _ := src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || got[0].Alive {
		t.Fatalf("a muse acp server must not hold the session: %+v", got)
	}
	// A TUI in the session's cwd does (open files unavailable, as on macOS).
	procs.argv[20] = []string{"muse"}
	got, _ = src.Discover(context.Background(), time.Now().Add(-time.Hour))
	if len(got) != 1 || !got[0].Alive || got[0].PID != 20 {
		t.Fatalf("a muse TUI in the cwd holds the session: %+v", got)
	}
}

func TestMuseWatchDirs(t *testing.T) {
	src := &MuseSource{Dirs: func() []MuseDir { return []MuseDir{{Dir: "/d/muse"}, {}} }}
	w := src.WatchDirs()
	if len(w) != 1 || w[0].Path != filepath.Join("/d/muse", "sessions") || w[0].Depth != 4 {
		t.Fatalf("watch dirs: %+v", w)
	}
}

func TestMuseApprovalAndUserInputStatus(t *testing.T) {
	lines := strings.Join([]string{
		`{"recorded_at":1,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"started","prompt":"go"}}}`,
		// LLM judge approves without human intervention -> stays working.
		`{"recorded_at":2,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","presentation_phase":"automated_reviewing"}}}`,
		`{"recorded_at":3,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"automated_review_completed","status":"approved"}}}`,
		`{"recorded_at":4,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"decision_applied"}}}`,
		// LLM judge escalates -> awaiting_decision, then decision_applied -> working.
		`{"recorded_at":5,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","presentation_phase":"automated_reviewing"}}}`,
		`{"recorded_at":6,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"automated_review_completed","status":"escalated"}}}`,
		`{"recorded_at":7,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"decision_applied"}}}`,
		// Direct human_pending -> awaiting_decision, then settled -> working.
		`{"recorded_at":8,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"requested","presentation_phase":"human_pending"}}}`,
		`{"recorded_at":9,"payload_type":"runtime.session","payload":{"kind":"approval","event":{"kind":"decision_applied"}}}`,
		// User input prompt -> awaiting_decision, then settled -> working.
		`{"recorded_at":10,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"user_input_prompt_requested"}}}`,
		`{"recorded_at":11,"payload_type":"runtime.session","payload":{"kind":"run","event":{"kind":"user_input_prompt_settled"}}}`,
	}, "\n") + "\n"

	evs := MuseEvents("s1", []byte(lines))
	var statuses []protocol.ChatStatus
	for _, ev := range evs {
		if ev.Kind == protocol.EventStatus {
			statuses = append(statuses, ev.Status)
		}
	}
	want := []protocol.ChatStatus{
		protocol.ChatStatusWorking,
		protocol.ChatStatusAwaitingDecision, protocol.ChatStatusWorking,
		protocol.ChatStatusAwaitingDecision, protocol.ChatStatusWorking,
		protocol.ChatStatusAwaitingDecision, protocol.ChatStatusWorking,
	}
	if !slices.Equal(statuses, want) {
		t.Fatalf("statuses = %v, want %v", statuses, want)
	}
}
