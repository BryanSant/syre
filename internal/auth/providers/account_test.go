package providers

import (
	"encoding/base64"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func jwtWith(claims string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

// The shapes are those the CLIs write (values made up).
func TestBundleAccount(t *testing.T) {
	files := func(kv ...string) *protocol.CredentialBundle {
		b := &protocol.CredentialBundle{Files: map[string][]byte{}}
		for i := 0; i+1 < len(kv); i += 2 {
			b.Files[kv[i]] = []byte(kv[i+1])
		}
		return b
	}
	cases := []struct {
		provider string
		b        *protocol.CredentialBundle
		want     string
	}{
		{"claude", files(".credentials.json", `{"claudeAiOauth":{}}`, ".claude.json", `{"oauthAccount":{"emailAddress":"dev@example.com","displayName":"Dev"}}`), "dev@example.com"},
		{"claude", files(".credentials.json", `{"claudeAiOauth":{}}`), ""},
		{"codex", files("auth.json", `{"tokens":{"id_token":"`+jwtWith(`{"email":"dev@example.com"}`)+`","account_id":"acct-1"}}`), "dev@example.com"},
		{"codex", files("auth.json", `{"tokens":{"account_id":"acct-1"}}`), "acct-1"},
		{"codex", files("auth.json", `{"OPENAI_API_KEY":"sk-proj-0123456789abcdWXYZ","tokens":null}`), "key …WXYZ"},
		// copilot: config.json with comment lines; the last logged-in user wins.
		{"copilot", files("copilot/config.json", "// User settings belong in settings.json.\n// This file is managed automatically.\n{\n  \"loggedInUsers\": [{\"host\": \"https://github.com\", \"login\": \"old\", \"kind\": \"oauth\"}],\n  \"lastLoggedInUser\": {\"host\": \"https://github.com\", \"login\": \"dev\"}\n}\n"), "dev"},
		{"copilot", files("copilot/config.json", `{"lastLoggedInUser":{"host":"https://ghe.example.com","login":"dev"}}`), "dev@ghe.example.com"},
		// No copilot login: gh's active user (not every user it knows).
		{"copilot", files("copilot/config.json", `{"firstLaunchAt":"x"}`, "gh/hosts.yml", "github.com:\n    git_protocol: ssh\n    users:\n        other:\n        dev:\n    user: dev\n"), "dev"},
		{"grok", files("auth.json", `{"https://auth.x.ai::abc":{"key":"`+jwtWith(`{"sub":"x"}`)+`","email":"dev@example.com","user_id":"u"}}`), "dev@example.com"},
		{"agy", files(".gemini/antigravity-cli/antigravity-oauth-token", `{"token":{"access_token":"ya29.tok","refresh_token":"1//rt","expiry":"2026-12-09T05:00:00Z"},"auth_method":"oauth","id_token_email":"dev@example.com"}`), "dev@example.com"},
		{"agy", files("gcloud/application_default_credentials.json", `{"account":"","refresh_token":"r"}`, "gemini/google_accounts.json", `{"active":"dev@example.com","old":[]}`), "dev@example.com"},
		{"agy", files("gcloud/application_default_credentials.json", `{"account":"dev@example.com"}`), "dev@example.com"},
		{"muse", files("auth.json", `{"schema_version":1,"providers":{"meta":{"access_token":"t","user_full_name":"Dev","user_email":"dev@example.com"}}}`), "dev@example.com"},
		{"pi", files("auth.json", `{"anthropic":{"type":"oauth","access":"a","refresh":"r"},"openai":{"type":"api_key","key":"sk-0123456789abcdefWXYZ"}}`), "key …WXYZ"},
		{"opencode", files("data/opencode/auth.json", `{"openrouter":{"type":"api","key":"sk-or-0123456789abcdQRST"}}`), "key …QRST"},
		{"opencode", files("data/opencode/auth.json", `{"anthropic":{"type":"oauth","refresh":"r","access":"a","expires":1}}`), ""},
		{"kiro", &protocol.CredentialBundle{EnvVars: map[string]string{"KIRO_API_KEY": "kiro-0123456789abcdLMNO"}}, "key …LMNO"},
	}
	for i, c := range cases {
		if got := BundleAccount(c.provider, c.b); got != c.want {
			t.Errorf("%d %s: %q, want %q", i, c.provider, got, c.want)
		}
	}
}

// Settings or an empty store sign nothing in.
func TestBundleSignedIn(t *testing.T) {
	f := func(name, data string) *protocol.CredentialBundle {
		return &protocol.CredentialBundle{Files: map[string][]byte{name: []byte(data)}}
	}
	cases := []struct {
		provider string
		b        *protocol.CredentialBundle
		want     bool
	}{
		{"claude", f(".claude.json", `{}`), false},
		{"claude", f(".credentials.json", `{"claudeAiOauth":{}}`), true},
		{"pi", f("auth.json", `{}`), false},
		{"pi", f("auth.json", `{"openai":{"type":"api_key","key":"k"}}`), true},
		{"copilot", f("copilot/config.json", "// managed\n{\"firstLaunchAt\":\"x\"}"), false},
		{"copilot", f("copilot/config.json", `{"lastLoggedInUser":{"host":"https://github.com","login":"dev"}}`), true},
		{"agy", f(".gemini/antigravity-cli/antigravity-oauth-token", `{"token":{"access_token":"","refresh_token":"1//rt"},"id_token_email":"dev@example.com"}`), true},
		{"agy", f(".gemini/antigravity-cli/antigravity-oauth-token", `{"token":{"access_token":"","refresh_token":""},"id_token_email":"dev@example.com"}`), false},
		{"agy", f("gcloud/application_default_credentials.json", `{"refresh_token":"1//rt"}`), true},
		{"muse", f("auth.json", `{"schema_version":1,"providers":{}}`), false},
		{"opencode", f("data/opencode/auth.json", `{"x":{"type":"api","key":"k"}}`), true},
		{"grok", nil, false},
	}
	for i, c := range cases {
		if got := BundleSignedIn(c.provider, c.b); got != c.want {
			t.Errorf("%d %s: %v, want %v", i, c.provider, got, c.want)
		}
	}
}
