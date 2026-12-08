package observe

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Message builders for the agent-host conversation format (agenthost.go).
func cursorUser(query, ts string) map[string]any {
	return map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
		"text": "<timestamp>" + ts + "</timestamp>\n<user_query>\n" + query + "\n</user_query>"}}}
}

func cursorCall(id, tool string, args map[string]any) map[string]any {
	return map[string]any{"role": "assistant", "id": "m-" + id, "content": []any{
		map[string]any{"type": "reasoning", "text": "thinking"},
		map[string]any{"type": "tool-call", "toolCallId": id, "toolName": tool, "args": args}}}
}

func cursorResult(id, tool, result string) map[string]any {
	return map[string]any{"role": "tool", "id": "r-" + id, "content": []any{
		map[string]any{"type": "tool-result", "toolCallId": id, "toolName": tool, "result": result}}}
}

func cursorText(id, text string) map[string]any {
	return map[string]any{"role": "assistant", "id": id, "content": []any{map[string]any{"type": "text", "text": text}}}
}

func TestCursorEventsTimesEarlierTurnsByTheirPrompt(t *testing.T) {
	msgs := []cursorMessage{}
	for i, m := range []any{
		cursorUser("one", "Friday, Nov 13, 2026, 7:54 PM (UTC-5)"), cursorText("a", "done"),
		cursorUser("two", "Friday, Nov 13, 2026, 9:00 PM (UTC-5)"), cursorText("b", "done too"),
	} {
		b, _ := json.Marshal(m)
		var cm cursorMessage
		_ = json.Unmarshal(b, &cm)
		cm.BlobID = string(rune('a' + i))
		msgs = append(msgs, cm)
	}
	mod := time.Date(2026, 11, 14, 3, 0, 0, 0, time.UTC)
	evs := CursorEvents("s", "", msgs, mod)
	want := time.Date(2026, 11, 14, 0, 54, 0, 0, time.UTC)
	if !evs[0].At.Equal(want) || !evs[len(evs)-1].At.Equal(mod) {
		t.Fatalf("times: first %v (want %v), last %v (want %v)", evs[0].At, want, evs[len(evs)-1].At, mod)
	}
}

func TestCursorTimestamp(t *testing.T) {
	for in, want := range map[string]time.Time{
		"Friday, Nov 13, 2026, 7:54 PM (UTC-5)":    time.Date(2026, 11, 14, 0, 54, 0, 0, time.UTC),
		"Monday, Jan 5, 2026, 12:05 AM (UTC+5:30)": time.Date(2026, 1, 4, 18, 35, 0, 0, time.UTC),
		"Tuesday, Mar 3, 2026, 9:00 AM (UTC)":      time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC),
		"yesterday":                                {},
		"Friday, Nov 13, 2026, 7:54 PM":            {},
		"Friday, Nov 13, 2026, 25:99 PM (UTC-5)":   {},
	} {
		if got := cursorTimestamp(in); !got.Equal(want) {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}

func TestCursorRootMessageIDsStopsAtGarbage(t *testing.T) {
	id := make([]byte, 32)
	id[0] = 0xab
	root := append([]byte{0x0a, 32}, id...)
	if got := cursorRootMessageIDs(root); len(got) != 1 || got[0][:2] != "ab" {
		t.Fatalf("ids: %v", got)
	}
	if got := cursorRootMessageIDs(append(root, 0x0a, 40, 1, 2)); len(got) != 1 {
		t.Fatalf("truncated field: %v", got)
	}
	if got := cursorRootMessageIDs([]byte{0xff, 0xff}); len(got) != 0 {
		t.Fatalf("garbage: %v", got)
	}
}

// readCursorRecording reads a recorded grok 2.0 conversation (testdata/interrupt).
func readCursorRecording(t *testing.T, file string) []cursorMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "interrupt", file))
	if err != nil {
		t.Fatal(err)
	}
	var fix struct {
		Messages []cursorMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	return fix.Messages
}

// grok 2.0.15 closes each turn a Ctrl-C cancelled when the next prompt starts, marking the
// step it was in: empty (thinking), the streamed text (mid-reply), or the running shell
// call (mid-tool), whose result is an error only in its providerOptions. Each ends its turn
// cancelled; finished turns end as usual.
func TestCursorEventsEndInterruptedStepsCancelled(t *testing.T) {
	msgs := readCursorRecording(t, "grok-host-next-prompt.json")
	var ends []protocol.StopReason
	var shell *protocol.AgentToolCall
	for _, ev := range CursorEvents("s", "", msgs, time.Now()) {
		switch {
		case ev.Kind == protocol.EventTurnEnd:
			ends = append(ends, ev.StopReason)
		case ev.Kind == protocol.EventToolCall && strings.HasPrefix(ev.ToolCall.ID, "call-4b497623"):
			shell = ev.ToolCall
		}
	}
	want := []protocol.StopReason{protocol.StopEndTurn, protocol.StopCancelled, protocol.StopEndTurn, protocol.StopCancelled,
		protocol.StopCancelled, protocol.StopEndTurn, protocol.StopEndTurn, protocol.StopCancelled, protocol.StopEndTurn}
	if !slices.Equal(ends, want) {
		t.Errorf("turn ends = %v, want %v", ends, want)
	}
	if shell == nil || shell.Status != protocol.ToolFailed {
		t.Errorf("interrupted shell call = %+v, want failed", shell)
	}
}

// An interrupted step whose call got no result still ends its turn cancelled, at the next
// prompt.
func TestCursorEventsInterruptedCallWithoutResultEndsAtTheNextPrompt(t *testing.T) {
	msgs := readCursorRecording(t, "grok-host-next-prompt.json")
	i := slices.IndexFunc(msgs, func(m cursorMessage) bool {
		return m.Role == "tool" && strings.Contains(string(m.Content), "interrupted by the user")
	})
	if i < 0 {
		t.Fatal("no interrupted shell result in the recording")
	}
	msgs = slices.Delete(slices.Clone(msgs), i, i+1)
	evs := CursorEvents("s", "", msgs, time.Now())
	last := -1
	for j, ev := range evs {
		if ev.Kind == protocol.EventUserMessage {
			last = j
		}
	}
	if last < 2 || evs[last-2].Kind != protocol.EventTurnEnd || evs[last-2].StopReason != protocol.StopCancelled ||
		evs[last-1].Kind != protocol.EventStatus || evs[last-1].Status != protocol.ChatStatusIdle {
		t.Fatalf("events before the last prompt: %+v", evs[max(0, last-3):last+1])
	}
}

// grok 2.0.15 moves a shell still running after its wait to the background (its result's
// outputDigest: backgroundReason, shellId) and tells the model it ended with a
// <system-reminder>, no prompt of the user's: the shell is a job from start to end.
func TestCursorEventsGrokBackgroundedShell(t *testing.T) {
	var jobs []protocol.AgentJob
	prompts := 0
	for _, ev := range CursorEvents("s", "", readCursorRecording(t, "grok-host-next-prompt.json"), time.Now()) {
		if ev.Kind == protocol.EventJob {
			jobs = append(jobs, *ev.Job)
		}
		if ev.Kind == protocol.EventUserMessage {
			prompts++
		}
	}
	if prompts != 8 {
		t.Errorf("prompts = %d, want 8 (the reminder is none)", prompts)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs = %+v, want the shell's start and end", jobs)
	}
	start, end := jobs[0], jobs[1]
	if start.Kind != protocol.JobShell || start.TaskID != "810837" || !start.Background || start.Status != protocol.JobRunning ||
		start.Command != "python3 check.py" || start.PID != 4242 ||
		start.OutputFile != "/Users/user/.grok/agent-host/projects/work-proj/terminals/810837.txt" {
		t.Errorf("start = %+v", start)
	}
	if end.TaskID != "810837" || end.Status != protocol.JobDone || end.ExitCode == nil || *end.ExitCode != 0 {
		t.Errorf("end = %+v", end)
	}
}
