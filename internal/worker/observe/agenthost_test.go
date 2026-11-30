package observe

import (
	"encoding/json/v2"
	"testing"
	"time"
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
