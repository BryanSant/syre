package providers

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockJSONClient(status int, body string) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}
}

func TestClaudeHarvestPrepareStripAndRefresh(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expMs := time.Now().UTC().Add(30 * time.Minute).UnixMilli()
	rawCreds, _ := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":  "acc-1",
			"refreshToken": "ref-1",
			"expiresAt":    expMs,
		},
	})
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), rawCreds, 0o600); err != nil {
		t.Fatal(err)
	}

	p := &ClaudeProvider{}
	bundle, exp, err := p.Harvest(home)
	if err != nil {
		t.Fatalf("Harvest: %v", err)
	}
	if exp == nil || exp.UnixMilli() != expMs {
		t.Fatalf("expiresAt = %v, want %d", exp, expMs)
	}

	// StripForLease removes refreshToken.
	stripped := p.StripForLease(bundle)
	if strings.Contains(string(stripped.Files[".credentials.json"]), "ref-1") {
		t.Fatalf("StripForLease leaked refreshToken")
	}
	if !strings.Contains(string(stripped.Files[".credentials.json"]), "acc-1") {
		t.Fatalf("StripForLease dropped accessToken")
	}

	// Ephemeral slot (PersistentDir: false) wipes entire dir.
	slotDir := filepath.Join(t.TempDir(), ".syre-auth-task1")
	env, cleanup, err := p.PrepareSlot(slotDir, stripped, SlotOptions{
		Overlay: map[string][]byte{"settings.json": []byte(`{"theme":"dark"}`)},
	})
	if err != nil {
		t.Fatalf("PrepareSlot: %v", err)
	}
	if !hasEnv(env, "CLAUDE_CONFIG_DIR="+filepath.Join(slotDir, "claude")) {
		t.Fatalf("missing CLAUDE_CONFIG_DIR in %v", env)
	}
	if _, err := os.Stat(filepath.Join(slotDir, "claude", "settings.json")); err != nil {
		t.Fatalf("expected overlay settings.json: %v", err)
	}
	cleanup()
	if _, err := os.Stat(slotDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral slotDir to be removed")
	}

	// Persistent slot (chats) wipes only auth files and keeps transcripts/settings.
	chatDir := filepath.Join(t.TempDir(), "chat-1")
	_, chatCleanup, err := p.PrepareSlot(chatDir, stripped, SlotOptions{PersistentDir: true})
	if err != nil {
		t.Fatalf("PrepareSlot(persistent): %v", err)
	}
	transcriptPath := filepath.Join(chatDir, "claude", "projects", "session.jsonl")
	_ = os.MkdirAll(filepath.Dir(transcriptPath), 0o700)
	_ = os.WriteFile(transcriptPath, []byte(`{"msg":"hi"}`), 0o600)
	chatCleanup()
	if _, err := os.Stat(filepath.Join(chatDir, "claude", ".credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("expected .credentials.json to be wiped on persistent chat cleanup")
	}
	if _, err := os.Stat(transcriptPath); err != nil {
		t.Fatalf("expected chat transcript to survive cleanup: %v", err)
	}

	// OAuth Refresh against mock HTTP client.
	p.TokenURL = "https://oauth.example.test/token"
	p.HTTPClient = mockJSONClient(http.StatusOK, `{"access_token":"acc-2","refresh_token":"ref-2","expires_in":3600}`)
	refreshed, newExp, err := p.Refresh(context.Background(), bundle)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if newExp == nil || !strings.Contains(string(refreshed.Files[".credentials.json"]), "acc-2") {
		t.Fatalf("unexpected refreshed bundle: %s, exp=%v", string(refreshed.Files[".credentials.json"]), newExp)
	}
}

func TestCodexStripAndRefreshAndOrphanSweep(t *testing.T) {
	rawAuth, _ := json.Marshal(map[string]any{
		"tokens": map[string]any{
			"access_token":  "codex-acc-1",
			"refresh_token": "codex-ref-1",
		},
	})
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{"auth.json": rawAuth}}
	p := &CodexProvider{}
	stripped := p.StripForLease(bundle)
	if strings.Contains(string(stripped.Files["auth.json"]), "codex-ref-1") {
		t.Fatalf("Codex StripForLease leaked refresh_token")
	}

	p.TokenURL = "https://oauth.example.test/token"
	p.HTTPClient = mockJSONClient(http.StatusOK, `{"access_token":"codex-acc-2","refresh_token":"codex-ref-2","expires_in":7200}`)
	refreshed, exp, err := p.Refresh(context.Background(), bundle)
	if err != nil || exp == nil || !strings.Contains(string(refreshed.Files["auth.json"]), "codex-acc-2") {
		t.Fatalf("Codex Refresh failed: err=%v exp=%v", err, exp)
	}

	// Orphan sweep removes .syre-auth-* dirs only.
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".syre-auth-orphan1"), 0o700)
	_ = os.MkdirAll(filepath.Join(root, "keep-me"), 0o700)
	if n := SweepOrphanedSlotDirs(root); n != 1 {
		t.Fatalf("SweepOrphanedSlotDirs = %d, want 1", n)
	}
	if _, err := os.Stat(filepath.Join(root, "keep-me")); err != nil {
		t.Fatalf("keep-me should not be swept")
	}
}

func hasEnv(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}
