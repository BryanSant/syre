package store

import (
	"encoding/json/v2"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// A stored event begins a turn exactly when the event it holds does.
func TestChatEventBeginsTurn(t *testing.T) {
	t.Parallel()
	row := func(ev protocol.AgentChatEvent) ChatEvent {
		t.Helper()
		raw, err := json.Marshal(ev, protocol.JSONOptions)
		if err != nil {
			t.Fatal(err)
		}
		return ChatEvent{Kind: ev.Kind, JSON: string(raw)}
	}
	cases := []struct {
		name string
		e    ChatEvent
		want bool
	}{
		{"user message", row(protocol.AgentChatEvent{Kind: protocol.EventUserMessage, Text: "hi"}), true},
		{"user message with no JSON", ChatEvent{Kind: protocol.EventUserMessage}, true},
		{"note of a Syre-started turn", row(protocol.AgentChatEvent{Kind: protocol.EventSyreNote, Text: "pulse", StartsTurn: true}), true},
		{"note with a prompt", row(protocol.AgentChatEvent{Kind: protocol.EventSyreNote, Text: "note"}), false},
		{"note that does not decode", ChatEvent{Kind: protocol.EventSyreNote, JSON: "{"}, false},
		{"agent message", row(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: "ok"}), false},
	}
	for _, c := range cases {
		if got := c.e.BeginsTurn(); got != c.want {
			t.Errorf("%s: BeginsTurn = %v, want %v", c.name, got, c.want)
		}
	}
}
