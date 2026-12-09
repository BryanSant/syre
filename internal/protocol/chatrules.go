package protocol

import (
	"cmp"
	"fmt"
	"strings"
)

// Rules the hub and machines both apply, defined once so the two cannot drift.

// AdoptEligibleAgent reports whether agent supports adopting an observed CLI session
// into a managed Syre Agent Chat by resuming its AgentSessionID; why explains a refusal.
// The hub checks it before asking a machine to adopt, and the machine before adopting.
func AdoptEligibleAgent(agent string) (ok bool, why string) {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "claude", "codex", "grok", "agy", "copilot", "muse", "mock":
		return true, ""
	default:
		return false, fmt.Sprintf("%s does not support adopting observed sessions.", cmp.Or(agent, "This agent"))
	}
}

// IsPlaceholderChatTitle reports whether title is empty or a generic default name an
// agent gives a chat before it has a real one.
func IsPlaceholderChatTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "new chat", "new session", "untitled":
		return true
	}
	return false
}
