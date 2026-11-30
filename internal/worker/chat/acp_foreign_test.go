package chat

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// Frames of another session (a sub-agent's own, which grok 2.0 streams under its id)
// never reach the chat's turn.
func TestACPForeignSessionFramesDropped(t *testing.T) {
	s, rec, _ := openFake(t, fakeOpts{agent: "grok", fixture: "grok", scenario: "foreign_frames"}, protocol.AgentChatOpen{})
	if err := s.Prompt(context.Background(), protocol.AgentChatPrompt{TurnID: "t1", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	turnEnd(t, rec)
	var parent []string
	for _, ev := range rec.all() {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "child") {
			t.Errorf("another session's frame emitted: %s", b)
		}
		if ev.Kind == protocol.EventMessageDelta {
			parent = append(parent, ev.Text)
		}
	}
	if strings.Join(parent, "") != "parent text" {
		t.Errorf("deltas = %q", parent)
	}
}
