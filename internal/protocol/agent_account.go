package protocol

import (
	"slices"
	"strings"
	"time"
)

// knownAgents are the agent names a provider.disable target can mean as an agent-wide
// disable. Account ids that collide with these names are agent-wide unless scope is
// explicitly account.
var knownAgents = []string{"claude", "codex", "grok", "agy", "copilot", "muse", "opencode", "kiro", "pi", "mock"}

// CanonicalAgent is name lowercased and trimmed when it is a known agent; ok is false
// for any other name.
func CanonicalAgent(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if slices.Contains(knownAgents, name) {
		return name, true
	}
	return "", false
}

// LoggedIn reports that the account's login is good (or about to expire).
func (a AgentAccount) LoggedIn() bool {
	return a.Auth.State == AuthOK || a.Auth.State == AuthExpiring
}

// ChatUsable reports that the account can hold a chat: its agent supports chat and
// it is not logged out.
func (a AgentAccount) ChatUsable() bool {
	return a.ChatSupported && a.Auth.State != AuthLoggedOut
}

// ExhaustedWindow returns the account's exhausted usage window whose reset time is
// still in the future (or unknown), if any.
func (a AgentAccount) ExhaustedWindow(now time.Time) (AgentRateLimit, bool) {
	for _, u := range a.Usage {
		if u.State == RateLimitExhausted && (u.ResetsAt == nil || u.ResetsAt.After(now)) {
			return u, true
		}
	}
	return AgentRateLimit{}, false
}
