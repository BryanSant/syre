package providers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestDiscoverMultipleClaudeDirsAndEnvKey(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	// Primary ~/.claude
	mustWriteFile(t, filepath.Join(home, ".claude", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok1","refreshToken":"ref1","expiresAt":4102444800000}}`)
	mustWriteFile(t, filepath.Join(home, ".claude", ".claude.json"),
		`{"oauthAccount":{"emailAddress":"personal@example.com"}}`)

	// Second subscription ~/.claude2
	mustWriteFile(t, filepath.Join(home, ".claude2", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok2","refreshToken":"ref2","expiresAt":4102444800000}}`)
	mustWriteFile(t, filepath.Join(home, ".claude2", ".claude.json"),
		`{"oauthAccount":{"emailAddress":"work@example.com"}}`)

	// Duplicate account in ~/.claude3 should be deduplicated
	mustWriteFile(t, filepath.Join(home, ".claude3", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"tok2b","refreshToken":"ref2b","expiresAt":4102444800000}}`)
	mustWriteFile(t, filepath.Join(home, ".claude3", ".claude.json"),
		`{"oauthAccount":{"emailAddress":"WORK@example.com"}}`)

	// Unrelated dir ~/.claude-empty with only settings (not signed in) should be skipped
	mustWriteFile(t, filepath.Join(home, ".claude-empty", ".claude.json"), `{}`)

	// Non-matching prefix dir ~/.clauderc should be skipped
	mustWriteFile(t, filepath.Join(home, ".clauderc", ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"nope","refreshToken":"nope","expiresAt":4102444800000}}`)

	env := []string{
		"ANTHROPIC_API_KEY=sk-ant-api03-1234567890abcdef",
	}

	found := Discover(&ClaudeProvider{}, home, env)
	if len(found) != 3 {
		t.Fatalf("got %d discovered credentials, want 3: %+v", len(found), found)
	}

	if got := BundleAccount("claude", found[0].Bundle); got != "personal@example.com" || found[0].AuthType != protocol.SubscriptionAuthOAuthBundle || !found[0].RefreshSupported {
		t.Fatalf("found[0] = account %q auth=%s refresh=%v", got, found[0].AuthType, found[0].RefreshSupported)
	}
	if got := BundleAccount("claude", found[1].Bundle); got != "work@example.com" || found[1].Source != ".claude2" || !found[1].RefreshSupported {
		t.Fatalf("found[1] = account %q source=%q refresh=%v", got, found[1].Source, found[1].RefreshSupported)
	}
	if got := BundleAccount("claude", found[2].Bundle); got != "key …cdef" || found[2].AuthType != protocol.SubscriptionAuthAPIKey || found[2].RefreshSupported || found[2].Source != "env:ANTHROPIC_API_KEY" {
		t.Fatalf("found[2] = account %q auth=%s refresh=%v source=%q", got, found[2].AuthType, found[2].RefreshSupported, found[2].Source)
	}
}

func TestDiscoverGrokLoginAndAPIKey(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	// Machine with only XAI_API_KEY in env (no ~/.grok/auth.json)
	found := Discover(&GrokProvider{}, home, []string{"XAI_API_KEY=xai-abcdefghijklmnop9876"})
	if len(found) != 1 {
		t.Fatalf("got %d discovered grok credentials, want 1", len(found))
	}
	if got := BundleAccount("grok", found[0].Bundle); got != "key …9876" || found[0].AuthType != protocol.SubscriptionAuthAPIKey {
		t.Fatalf("grok env cred = account %q auth=%s", got, found[0].AuthType)
	}

	// Machine with ~/.grok and ~/.grok-alt
	mustWriteFile(t, filepath.Join(home, ".grok", "auth.json"),
		`{"default":{"email":"dev@example.com","token":"t1"}}`)
	mustWriteFile(t, filepath.Join(home, ".grok-alt", "auth.json"),
		`{"default":{"email":"partner@example.com","token":"t2"}}`)

	found = Discover(&GrokProvider{}, home, nil)
	if len(found) != 2 {
		t.Fatalf("got %d discovered grok logins, want 2", len(found))
	}
	if got := BundleAccount("grok", found[0].Bundle); got != "dev@example.com" {
		t.Fatalf("grok[0] = %q", got)
	}
	if got := BundleAccount("grok", found[1].Bundle); got != "partner@example.com" || found[1].Source != ".grok-alt" {
		t.Fatalf("grok[1] = %q source=%q", got, found[1].Source)
	}
}

func TestDiscoverKiroAPIKeyOnly(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	found := Discover(&KiroProvider{}, home, []string{"KIRO_API_KEY=kiro-key-1234567890abcd"})
	if len(found) != 1 {
		t.Fatalf("got %d kiro creds, want 1", len(found))
	}
	if found[0].AuthType != protocol.SubscriptionAuthAPIKey || BundleAccount("kiro", found[0].Bundle) != "key …abcd" {
		t.Fatalf("unexpected kiro cred: %+v", found[0])
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
