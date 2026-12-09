package protocol

import "testing"

func TestAdoptEligibleAgent(t *testing.T) {
	t.Parallel()
	for _, a := range []string{"claude", "codex", "grok", "agy", "copilot", "muse", "mock", " Claude "} {
		if ok, why := AdoptEligibleAgent(a); !ok {
			t.Errorf("%q should be eligible, got %q", a, why)
		}
	}
	// An agent with no observer (opencode, kiro, pi) has no observed session id to resume;
	// cursor is gated until chats/ vs acp-sessions/ is verified.
	for _, a := range []string{"cursor", "opencode", "kiro", "pi", "shell", ""} {
		if ok, why := AdoptEligibleAgent(a); ok || why == "" {
			t.Errorf("%q: ok=%v why=%q, want a refusal", a, ok, why)
		}
	}
}

func TestIsPlaceholderChatTitle(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"", "  ", "New chat", "new session", "UNTITLED"} {
		if !IsPlaceholderChatTitle(s) {
			t.Errorf("%q should be a placeholder", s)
		}
	}
	for _, s := range []string{"Fix the build", "New session - 2026-12-08T16:17:06Z"} {
		if IsPlaceholderChatTitle(s) {
			t.Errorf("%q should not be a placeholder", s)
		}
	}
}
