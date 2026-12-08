package chat

import (
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// providerBillingURLs maps normalized provider or agent names to their credit/billing
// top-up pages so BYOK / API-key accounts can show a direct link when credits run out.
var providerBillingURLs = map[string]string{
	"openrouter": "https://openrouter.ai/settings/credits",
	"anthropic":  "https://console.anthropic.com/settings/billing",
	"claude":     "https://console.anthropic.com/settings/billing",
	"openai":     "https://platform.openai.com/settings/organization/billing/overview",
	"codex":      "https://platform.openai.com/settings/organization/billing/overview",
	"xai":        "https://console.x.ai",
	"grok":       "https://console.x.ai",
	"google":     "https://aistudio.google.com/spend",
	"gemini":     "https://aistudio.google.com/spend",
	"agy":        "https://aistudio.google.com/spend",
	"deepseek":   "https://platform.deepseek.com/top_up",
	"groq":       "https://console.groq.com/settings/billing",
	"fireworks":  "https://fireworks.ai/account/billing",
	"together":   "https://api.together.xyz/settings/billing",
	"mistral":    "https://console.mistral.ai/billing",
	"kiro":       "https://app.kiro.dev/account/usage",
	"copilot":    "https://github.com/settings/billing",
}

// BillingURLFor returns the vendor billing/credit top-up URL for an agent and optional
// model ID (which for multi-provider agents like opencode and pi carries a "provider/model"
// prefix). Returns "" when no canonical billing URL is known.
func BillingURLFor(agent, model string) string {
	if p, _, ok := strings.Cut(strings.TrimSpace(model), "/"); ok {
		if u := providerBillingURLs[strings.ToLower(strings.TrimSpace(p))]; u != "" {
			return u
		}
	}
	return providerBillingURLs[strings.ToLower(strings.TrimSpace(agent))]
}

// isCreditExhaustedText reports whether an error message indicates depleted prepaid/API
// credits or a billing hard limit (as opposed to a time-boxed subscription window).
func isCreditExhaustedText(s string) bool {
	low := strings.ToLower(s)
	for _, needle := range []string{
		"credit balance is too low",
		"insufficient credits",
		"insufficient_quota",
		"insufficient quota",
		"out of credits",
		"payment required",
		"status 402",
		"http 402",
		"402 payment",
		"billing hard limit",
		"exceeded your current quota",
		"add credits",
		"top up",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// enrichBillingError turns an error that says prepaid credits ran out into a usage limit
// on the credits window (no reset time: credits come back only when topped up), with the
// provider's top-up page when one is known. A subscription's time window (five_hour,
// seven_day, ...) gets no billing link: buying credits does not reopen it.
func enrichBillingError(ce *protocol.AgentChatError, agent, model, raw string) {
	if ce == nil || !(isCreditExhaustedText(raw) || isCreditExhaustedText(ce.Message)) {
		return
	}
	ce.Kind = protocol.ErrKindUsageLimit
	ce.Window = protocol.RateLimitWindowCredits
	ce.ResetsAt = nil
	ce.Retryable = false
	if ce.BillingURL == "" {
		ce.BillingURL = BillingURLFor(agent, model)
	}
}
