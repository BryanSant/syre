package chat

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestBillingURLFor(t *testing.T) {
	cases := []struct{ agent, model, want string }{
		{"opencode", "openrouter/anthropic/claude-sonnet", "https://openrouter.ai/settings/credits"},
		{"pi", "anthropic/claude-opus", "https://console.anthropic.com/settings/billing"},
		{"pi", "OpenAI/gpt-5", "https://platform.openai.com/settings/organization/billing/overview"},
		{"kiro", "", "https://app.kiro.dev/account/usage"},
		{"opencode", "", ""},     // multi-provider with no model: no guess
		{"pi", "local/qwen", ""}, // an unknown provider, and pi has none of its own
		{"claude", "sonnet", "https://console.anthropic.com/settings/billing"},
	}
	for _, tc := range cases {
		if got := BillingURLFor(tc.agent, tc.model); got != tc.want {
			t.Errorf("BillingURLFor(%q, %q) = %q, want %q", tc.agent, tc.model, got, tc.want)
		}
	}
}

// TestEnrichBillingError: only text that says prepaid credits ran out becomes a credits
// usage limit with a top-up link; a subscription window keeps its own window and reset,
// and gets no billing link.
func TestEnrichBillingError(t *testing.T) {
	resets := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		in         protocol.AgentChatError
		agent      string
		model      string
		wantKind   protocol.ErrorKind
		wantWindow string
		wantURL    string
		wantResets bool
	}{
		{name: "anthropic credit balance", in: protocol.AgentChatError{Kind: protocol.ErrKindOther, Message: "HTTP 402: Your credit balance is too low", Retryable: true},
			agent: "pi", model: "anthropic/claude-opus", wantKind: protocol.ErrKindUsageLimit, wantWindow: protocol.RateLimitWindowCredits,
			wantURL: "https://console.anthropic.com/settings/billing"},
		{name: "openai insufficient_quota", in: protocol.AgentChatError{Kind: protocol.ErrKindRateLimit, Message: "429 insufficient_quota"},
			agent: "opencode", model: "openai/gpt-5", wantKind: protocol.ErrKindUsageLimit, wantWindow: protocol.RateLimitWindowCredits,
			wantURL: "https://platform.openai.com/settings/organization/billing/overview"},
		{name: "subscription window", in: protocol.AgentChatError{Kind: protocol.ErrKindUsageLimit, Message: "You've hit your 5-hour limit", Window: "five_hour", ResetsAt: &resets},
			agent: "claude", wantKind: protocol.ErrKindUsageLimit, wantWindow: "five_hour", wantResets: true},
		{name: "unrelated failure", in: protocol.AgentChatError{Kind: protocol.ErrKindAuth, Message: "No API key found for the selected model."},
			agent: "pi", model: "anthropic/x", wantKind: protocol.ErrKindAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ce := tc.in
			enrichBillingError(&ce, tc.agent, tc.model, ce.Message)
			if ce.Kind != tc.wantKind || ce.Window != tc.wantWindow || ce.BillingURL != tc.wantURL || (ce.ResetsAt != nil) != tc.wantResets {
				t.Fatalf("got kind=%s window=%q url=%q resets=%v", ce.Kind, ce.Window, ce.BillingURL, ce.ResetsAt)
			}
			if tc.wantWindow == protocol.RateLimitWindowCredits && ce.Retryable {
				t.Error("out of credits is not retryable")
			}
		})
	}
	enrichBillingError(nil, "pi", "", "out of credits") // no panic
}
