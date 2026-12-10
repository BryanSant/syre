package providers

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestClassifySecret(t *testing.T) {
	t.Parallel()
	year := 365 * 24 * time.Hour
	for _, tc := range []struct {
		provider, secret string
		want             SecretKind
	}{
		{"claude", "sk-ant-oat01-0123456789abcdef", SecretKind{protocol.SubscriptionAuthLongLivedToken, "CLAUDE_CODE_OAUTH_TOKEN", year}},
		{"claude", "  sk-ant-oat01-0123456789abcdef\r\n", SecretKind{protocol.SubscriptionAuthLongLivedToken, "CLAUDE_CODE_OAUTH_TOKEN", year}},
		{"claude", "sk-ant-api03-0123456789abcdef", SecretKind{protocol.SubscriptionAuthAPIKey, "ANTHROPIC_API_KEY", 0}},
		{"copilot", "github_pat_0123456789abcdef", SecretKind{protocol.SubscriptionAuthLongLivedToken, "COPILOT_GITHUB_TOKEN", 0}},
		{"codex", "sk-proj-0123456789abcdef", SecretKind{protocol.SubscriptionAuthAPIKey, "OPENAI_API_KEY", 0}},
		{"grok", "xai-0123456789abcdefgh", SecretKind{protocol.SubscriptionAuthAPIKey, "XAI_API_KEY", 0}},
		{"kiro", "0123456789abcdefgh", SecretKind{protocol.SubscriptionAuthAPIKey, "KIRO_API_KEY", 0}},
	} {
		got, err := ClassifySecret(tc.provider, tc.secret)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", tc.provider, got, err, tc.want)
		}
	}
	if _, err := ClassifySecret("claude", "short"); !errors.Is(err, ErrNotASecret) {
		t.Errorf("a short string: %v, want ErrNotASecret", err)
	}
	if _, err := ClassifySecret("nope", "sk-ant-oat01-0123456789abcdef"); err == nil {
		t.Error("an unknown provider classified a secret")
	}
}

// Every provider that discovery knows can take a secret, and every kind names the
// variable its CLI reads and a subscription auth type.
func TestEveryProviderHasItsSecretKinds(t *testing.T) {
	t.Parallel()
	for id := range discoverySpecs {
		if !TakesSecret(id) {
			t.Errorf("%s: discovered, but it takes no secret", id)
		}
	}
	for id, specs := range secretSpecs {
		if n := len(specs); n == 0 || len(specs[n-1].prefixes) != 0 {
			t.Errorf("%s: its last kind must take every secret no earlier one did", id)
		}
		for _, sp := range specs {
			if sp.kind.Env == "" || !isCredEnvKey(sp.kind.Env) {
				t.Errorf("%s: %q is not a credential variable (isCredEnvKey)", id, sp.kind.Env)
			}
			switch sp.kind.AuthType {
			case protocol.SubscriptionAuthLongLivedToken, protocol.SubscriptionAuthAPIKey:
			case protocol.SubscriptionAuthOAuthBundle:
				t.Errorf("%s: a secret is never a CLI's own sign-in", id)
			}
		}
	}
}

// A second account signed in with a long-lived token: its token file in its config
// directory is found as a long-lived token ending a year after the file was written, and
// a token or key in the environment is what its value says, whichever variable holds it.
func TestDiscoverLongLivedTokens(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	mustWriteFile(t, filepath.Join(home, ".claude2", ".claude.json"), `{}`)
	tokenFile := filepath.Join(home, ".claude2", TokenFileName)
	mustWriteFile(t, tokenFile, "sk-ant-oat01-fileaaaaaaaaaaaaaaaa\n")
	written := time.Now().Add(-100 * 24 * time.Hour)
	if err := os.Chtimes(tokenFile, written, written); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(home, ".claude3", TokenFileName), "not a token\n")

	found := Discover(&ClaudeProvider{}, home, []string{
		"CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-envbbbbbbbbbbbbbbbbb",
		"ANTHROPIC_API_KEY=sk-ant-oat01-envcccccccccccccccc", // a token in the key's variable
	})
	if len(found) != 3 {
		t.Fatalf("found %d, want 3: %+v", len(found), found)
	}
	// The environment's variables are read in the provider's order: the key's first.
	file, env2, env1 := found[0], found[1], found[2]
	if file.AuthType != protocol.SubscriptionAuthLongLivedToken || file.Source != ".claude2/"+TokenFileName || file.RefreshSupported ||
		file.Bundle.EnvVars["CLAUDE_CODE_OAUTH_TOKEN"] != "sk-ant-oat01-fileaaaaaaaaaaaaaaaa" {
		t.Fatalf("token file: %+v", file)
	}
	if file.ExpiresAt == nil || file.ExpiresAt.Sub(written.Add(365*24*time.Hour)).Abs() > time.Minute {
		t.Fatalf("token file ends %v, want a year after it was written", file.ExpiresAt)
	}
	if env1.AuthType != protocol.SubscriptionAuthLongLivedToken || env1.Source != "env:CLAUDE_CODE_OAUTH_TOKEN" || env1.ExpiresAt != nil {
		t.Fatalf("token in the environment: %+v", env1)
	}
	if env2.AuthType != protocol.SubscriptionAuthLongLivedToken || env2.Bundle.EnvVars["CLAUDE_CODE_OAUTH_TOKEN"] == "" || len(env2.Bundle.EnvVars) != 1 {
		t.Fatalf("a token in ANTHROPIC_API_KEY is kept as a token in its own variable: %+v", env2)
	}
}
