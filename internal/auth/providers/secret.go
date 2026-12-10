package providers

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// SecretKind is what one secret string (a token or a key a person pastes, or one found
// in a machine's environment) is for its provider: how it signs in, the variable the
// agent CLI reads it from, and how long it lasts.
type SecretKind struct {
	AuthType protocol.SubscriptionAuthType
	// Env is the variable the provider's CLI takes this kind of secret in.
	Env string
	// Lifetime is how long the provider's secrets of this kind last from the day they
	// are made (0: no fixed end, or not known).
	Lifetime time.Duration
}

// secretSpec is one kind of secret a provider has, told by its prefix.
type secretSpec struct {
	// prefixes the secret starts with; none: every secret no earlier spec took.
	prefixes []string
	kind     SecretKind
}

// A long-lived token is billed to the account's subscription plan and cannot be
// refreshed: it works until its fixed end (`claude setup-token`: one year) or until it
// is revoked. An API key is billed per token.
var secretSpecs = map[string][]secretSpec{
	"claude": {
		{prefixes: []string{"sk-ant-oat"}, kind: SecretKind{AuthType: protocol.SubscriptionAuthLongLivedToken, Env: "CLAUDE_CODE_OAUTH_TOKEN", Lifetime: 365 * 24 * time.Hour}},
		{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "ANTHROPIC_API_KEY"}},
	},
	// A GitHub token with the Copilot permission runs on the account's Copilot plan.
	"copilot":  {{kind: SecretKind{AuthType: protocol.SubscriptionAuthLongLivedToken, Env: "COPILOT_GITHUB_TOKEN"}}},
	"codex":    {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "OPENAI_API_KEY"}}},
	"grok":     {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "XAI_API_KEY"}}},
	"agy":      {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "GEMINI_API_KEY"}}},
	"muse":     {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "META_API_KEY"}}},
	"opencode": {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "OPENROUTER_API_KEY"}}},
	"kiro":     {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "KIRO_API_KEY"}}},
	"pi":       {{kind: SecretKind{AuthType: protocol.SubscriptionAuthAPIKey, Env: "OPENAI_API_KEY"}}},
}

// ErrNotASecret: the string is too short to be a token or a key.
var ErrNotASecret = errors.New("that is too short to be a token or an API key")

// TakesSecret reports whether a subscription of provider can be a token or a key.
func TakesSecret(provider string) bool {
	_, ok := secretSpecs[provider]
	return ok
}

// ClassifySecret tells what secret is for provider: the first of the provider's kinds
// whose prefix it has. The secret is only compared, never logged.
func ClassifySecret(provider, secret string) (SecretKind, error) {
	specs, ok := secretSpecs[provider]
	if !ok {
		return SecretKind{}, fmt.Errorf("unsupported provider: %s", provider)
	}
	secret = strings.TrimSpace(secret)
	if len(secret) < minKeyLen {
		return SecretKind{}, ErrNotASecret
	}
	for _, sp := range specs {
		if len(sp.prefixes) == 0 {
			return sp.kind, nil
		}
		for _, p := range sp.prefixes {
			if strings.HasPrefix(secret, p) {
				return sp.kind, nil
			}
		}
	}
	return SecretKind{}, fmt.Errorf("that is not a %s token or API key", provider)
}

// SecretBundle is the credential bundle of secret for provider, with its kind.
func SecretBundle(provider, secret string) (*protocol.CredentialBundle, SecretKind, error) {
	kind, err := ClassifySecret(provider, secret)
	if err != nil {
		return nil, SecretKind{}, err
	}
	return &protocol.CredentialBundle{EnvVars: map[string]string{kind.Env: strings.TrimSpace(secret)}}, kind, nil
}
