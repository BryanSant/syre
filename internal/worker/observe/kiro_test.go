package observe

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"strings"
	"testing"
)

// kiroRecordedLog is the recorded session's messages.jsonl (testdata/interrupt/kiro.json).
func kiroRecordedLog(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/interrupt/kiro.json")
	if err != nil {
		t.Fatal(err)
	}
	var fix struct {
		Messages []jsontext.Value `json:"messages"`
	}
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatal(err)
	}
	return kiroLog(t, fix.Messages)
}

// kiroLog writes recorded messages as kiro does, one compact record per line.
func kiroLog(t *testing.T, msgs []jsontext.Value) []byte {
	t.Helper()
	var log []byte
	for _, m := range msgs {
		m = m.Clone()
		if err := m.Compact(); err != nil {
			t.Fatal(err)
		}
		log = append(append(log, m...), '\n')
	}
	return log
}

// The recorded kiro-cli 3.9.0 session: a turn answered, then five interrupts (Esc
// mid-reply, Esc and Ctrl-C while thinking, Esc and Ctrl-C mid-tool on sleep 30), each
// ended cancelled by a turn_end.
func TestKiroEventsFromRecording(t *testing.T) {
	evs := KiroEvents("k1", kiroRecordedLog(t))
	got := strings.Join(grokSummary(evs), "\n")
	for _, want := range []string{
		"user_message:Reply with just the word pong.\nstatus:working\nmessage:pong\nturn_end:end_turn\nstatus:idle",
		"user_message:Think very carefully about whether 2^89-1\nstatus:working\nturn_end:cancelled\nstatus:idle",
		"user_message:Run this shell command again: sleep\nstatus:working\ntool_call:running:execute:Run: sleep 30\ntool_call:failed:execute:Run: sleep 30\nturn_end:cancelled\nstatus:idle",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("events:\n%s\nlack:\n%s", got, want)
		}
	}
	if n := strings.Count(got, "turn_end:cancelled"); n != 5 {
		t.Fatalf("cancelled turns = %d, want 5", n)
	}
	if evs[0].At.IsZero() || evs[0].At.UTC().Format("15:04:05") != "17:02:19" {
		t.Fatalf("first event at %v", evs[0].At)
	}
}
