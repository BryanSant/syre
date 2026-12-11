package protocol

import "testing"

// A turn begins at a user's message or at the note of a turn Syre started; a note that
// goes with a prompt (or into a running turn) begins nothing, and StartsTurn means
// nothing on another kind.
func TestAgentChatEventBeginsTurn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		ev   AgentChatEvent
		want bool
	}{
		{"user message", AgentChatEvent{Kind: EventUserMessage}, true},
		{"note of a Syre-started turn", AgentChatEvent{Kind: EventSyreNote, StartsTurn: true}, true},
		{"note with a prompt", AgentChatEvent{Kind: EventSyreNote}, false},
		{"agent message", AgentChatEvent{Kind: EventMessage}, false},
		{"mark on another kind", AgentChatEvent{Kind: EventNotice, StartsTurn: true}, false},
		{"turn end", AgentChatEvent{Kind: EventTurnEnd}, false},
	}
	for _, c := range cases {
		if got := c.ev.BeginsTurn(); got != c.want {
			t.Errorf("%s: BeginsTurn = %v, want %v", c.name, got, c.want)
		}
	}
}
