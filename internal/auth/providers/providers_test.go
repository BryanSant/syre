package providers

import (
	"context"
	"encoding/json/v2"
	"errors"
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
	var strippedDoc struct {
		Tokens map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal(stripped.Files["auth.json"], &strippedDoc); err != nil {
		t.Fatalf("unmarshal stripped codex auth.json: %v", err)
	}
	if rt, ok := strippedDoc.Tokens["refresh_token"].(string); !ok || rt != "" {
		t.Fatalf("Codex StripForLease refresh_token = %#v (ok=%v), want empty string", strippedDoc.Tokens["refresh_token"], ok)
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

func TestAgyOAuthTokenHarvestAndSlotRoundTrip(t *testing.T) {
	home := t.TempDir()
	// The user's own home, whose git config the slot's git keeps.
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	userGit := filepath.Join(userHome, ".gitconfig")
	if err := os.WriteFile(userGit, []byte("[user]\n\tname = Dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokPath := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokPath), 0o700); err != nil {
		t.Fatal(err)
	}
	wantJSON := agyTokenJSON("dev@example.com")
	if err := os.WriteFile(tokPath, []byte(wantJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	p := &AgyProvider{}
	bundle, _, err := p.Harvest(home)
	if err != nil {
		t.Fatalf("Harvest: %v", err)
	}
	if !BundleSignedIn("agy", bundle) {
		t.Fatalf("BundleSignedIn = false, want true")
	}
	if got := BundleAccount("agy", bundle); got != "dev@example.com" {
		t.Fatalf("BundleAccount = %q, want dev@example.com", got)
	}

	slot := t.TempDir()
	env, cleanup, err := p.PrepareSlot(slot, p.StripForLease(bundle), SlotOptions{})
	if err != nil {
		t.Fatalf("PrepareSlot: %v", err)
	}
	defer cleanup()
	m := envOf(env)
	if m["HOME"] != filepath.Join(slot, "xdg") || m["USERPROFILE"] != filepath.Join(slot, "xdg") {
		t.Fatalf("PrepareSlot HOME/USERPROFILE = %q/%q, want %q", m["HOME"], m["USERPROFILE"], filepath.Join(slot, "xdg"))
	}
	if m["GIT_CONFIG_GLOBAL"] != userGit {
		t.Fatalf("GIT_CONFIG_GLOBAL = %q, want the user's %q", m["GIT_CONFIG_GLOBAL"], userGit)
	}
	gotRaw, err := os.ReadFile(filepath.Join(m["HOME"], ".gemini", "antigravity-cli", "antigravity-oauth-token"))
	if err != nil || string(gotRaw) != wantJSON {
		t.Fatalf("slot token = %q, %v; want %q", gotRaw, err, wantJSON)
	}
}

func TestCopilotHarvestsWindowsGHHosts(t *testing.T) {
	home := t.TempDir()
	hostsPath := filepath.Join(home, "AppData", "Roaming", "GitHub CLI", "hosts.yml")
	if err := os.MkdirAll(filepath.Dir(hostsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostsPath, []byte("github.com:\n    user: octocat\n    oauth_token: gho_test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".copilot", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"firstLaunchAt":"2026-07-27T20:10:54.493Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p := &CopilotProvider{}
	bundle, _, err := p.Harvest(home)
	if err != nil {
		t.Fatalf("Harvest: %v", err)
	}
	if !BundleSignedIn("copilot", bundle) {
		t.Fatalf("BundleSignedIn = false, want true")
	}
	if got := BundleAccount("copilot", bundle); got != "octocat" {
		t.Fatalf("BundleAccount = %q, want octocat", got)
	}
}

func TestAgyRefreshRotatesGoogleOAuthToken(t *testing.T) {
	p := &AgyProvider{
		TokenURL:   "https://oauth2.test/token",
		HTTPClient: mockJSONClient(http.StatusOK, `{"access_token":"ya29.fresh","expires_in":3600}`),
	}
	bundle := &protocol.CredentialBundle{
		Files: map[string][]byte{
			"gcloud/application_default_credentials.json": []byte(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":"1//rt"}`),
		},
	}
	refreshed, exp, err := p.Refresh(context.Background(), bundle)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if exp == nil || time.Until(*exp) < 50*time.Minute {
		t.Fatalf("unexpected exp: %v", exp)
	}
	var doc map[string]any
	if err := json.Unmarshal(refreshed.Files["gcloud/application_default_credentials.json"], &doc); err != nil {
		t.Fatalf("unmarshal refreshed ADC: %v", err)
	}
	if got, _ := doc["access_token"].(string); got != "ya29.fresh" {
		t.Fatalf("access_token = %q, want ya29.fresh", got)
	}
}

func TestRefreshSlotFilesRewritesAtomically(t *testing.T) {
	slotDir := t.TempDir()
	claude := &ClaudeProvider{}
	initial := &protocol.CredentialBundle{
		Files: map[string][]byte{".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"old"}}`)},
	}
	_, cleanup, err := claude.PrepareSlot(slotDir, initial, SlotOptions{PersistentDir: true})
	if err != nil {
		t.Fatalf("PrepareSlot: %v", err)
	}
	defer cleanup()

	n, err := RefreshSlotFiles("claude", slotDir, map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"new"}}`),
		// A file the bundle gained since the slot was prepared: never created, since the
		// slot's cleanup would not know to remove it.
		".claude.json": []byte(`{"oauthAccount":{}}`),
	})
	if err != nil || n != 1 {
		t.Fatalf("RefreshSlotFiles = %d, %v; want 1 file rewritten", n, err)
	}
	if _, err := os.Stat(filepath.Join(slotDir, "claude", ".claude.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file the slot never held was created (stat err %v)", err)
	}
	raw, err := os.ReadFile(filepath.Join(slotDir, "claude", ".credentials.json"))
	if err != nil {
		t.Fatalf("read refreshed file: %v", err)
	}
	if !strings.Contains(string(raw), `"new"`) {
		t.Fatalf("got %s, want refreshed token", raw)
	}
}

// TestRefreshErrorsCarryNoResponseBody: a refused refresh is a typed rejection whose
// message names only the OAuth error code and description, never other body content
// (the message reaches the subscription's status reason and push notifications).
func TestRefreshErrorsCarryNoResponseBody(t *testing.T) {
	const secret = "sk-ant-ort01-SECRET"
	body := `{"error":"invalid_grant","error_description":"Refresh token revoked","echo":"` + secret + `"}`
	p := &ClaudeProvider{TokenURL: "https://oauth.test/token", HTTPClient: mockJSONClient(http.StatusBadRequest, body)}
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"a","refreshToken":"` + secret + `"}}`),
	}}
	_, _, err := p.Refresh(context.Background(), bundle)
	rejected, ok := errors.AsType[*RefreshRejectedError](err)
	if !ok {
		t.Fatalf("err = %v (%T), want *RefreshRejectedError", err, err)
	}
	if rejected.Code != "invalid_grant" || rejected.Status != http.StatusBadRequest {
		t.Fatalf("rejection = %+v", rejected)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the response body: %v", err)
	}

	p.HTTPClient = mockJSONClient(http.StatusServiceUnavailable, `{"detail":"`+secret+`"}`)
	_, _, err = p.Refresh(context.Background(), bundle)
	if _, ok := errors.AsType[*RefreshFailedError](err); !ok {
		t.Fatalf("a 503 = %v (%T), want *RefreshFailedError", err, err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the response body: %v", err)
	}
}

// TestRefreshSlotFilesSkipsCleanedSlotAndRefusesLinks: after a chat's cleanup removed its
// credential files, a refresh writes nothing; a link planted where a credential file was
// is refused rather than followed or replaced.
func TestRefreshSlotFilesSkipsCleanedSlotAndRefusesLinks(t *testing.T) {
	slotDir := t.TempDir()
	claude := &ClaudeProvider{}
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"old"}}`)}}
	_, cleanup, err := claude.PrepareSlot(slotDir, bundle, SlotOptions{PersistentDir: true})
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	files := map[string][]byte{".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"new"}}`)}
	if n, err := RefreshSlotFiles("claude", slotDir, files); err != nil || n != 0 {
		t.Fatalf("refresh of a cleaned slot = %d, %v; want 0, nil", n, err)
	}
	if _, err := os.Stat(filepath.Join(slotDir, "claude", ".credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refresh recreated a credential file the slot's cleanup removed")
	}

	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(slotDir, "claude", ".credentials.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := RefreshSlotFiles("claude", slotDir, files); err == nil {
		t.Fatal("a link in place of a credential file was not refused")
	}
	if raw, _ := os.ReadFile(target); string(raw) != "x" {
		t.Fatalf("the link's target was written: %q", raw)
	}
}

// TestEveryProviderRefreshesTheFilesItsSlotHolds: whatever layout a provider's
// PrepareSlot uses, RefreshSlotFiles (which finds it through AuthBaseDir) rewrites the
// very files the agent reads. A provider that materialized its bundle somewhere
// AuthBaseDir does not name would have a refreshed login silently skipped.
func TestEveryProviderRefreshesTheFilesItsSlotHolds(t *testing.T) {
	bundles := map[string]map[string]string{
		"claude":   {".credentials.json": `{"claudeAiOauth":{"accessToken":"old"}}`},
		"codex":    {"auth.json": `{"tokens":{"access_token":"old"}}`},
		"copilot":  {"gh/hosts.yml": "old", "copilot/config.json": `{"t":"old"}`},
		"grok":     {"auth.json": `{"t":"old"}`},
		"agy":      {"agy/credentials.json": `{"t":"old"}`},
		"muse":     {"auth.json": `{"t":"old"}`},
		"opencode": {"data/opencode/auth.json": `{"openrouter":{"type":"api","key":"old"}}`, "config/opencode/opencode.json": `{"t":"old"}`},
		"kiro":     {"auth.json": `{"t":"old"}`},
		"pi":       {"auth.json": `{"anthropic":{"type":"api_key","key":"old"}}`, "models.json": `{"t":"old"}`},
	}
	for _, id := range All() {
		t.Run(id, func(t *testing.T) {
			files, ok := bundles[id]
			if !ok {
				t.Fatalf("no sample bundle for provider %s: add one", id)
			}
			prov, _ := Get(id)
			slotDir := t.TempDir()
			b := &protocol.CredentialBundle{Files: map[string][]byte{}}
			fresh := map[string][]byte{}
			for k, v := range files {
				b.Files[k] = []byte(v)
				fresh[k] = []byte(strings.ReplaceAll(v, "old", "new"))
			}
			_, cleanup, err := prov.PrepareSlot(slotDir, b, SlotOptions{PersistentDir: true})
			if err != nil {
				t.Fatalf("PrepareSlot: %v", err)
			}
			defer cleanup()
			n, err := RefreshSlotFiles(id, slotDir, fresh)
			if err != nil || n != len(files) {
				t.Fatalf("RefreshSlotFiles = %d, %v; want all %d files rewritten", n, err, len(files))
			}
			for k := range files {
				raw, err := os.ReadFile(filepath.Join(AuthBaseDir(id, slotDir), filepath.FromSlash(k)))
				if err != nil || !strings.Contains(string(raw), "new") {
					t.Errorf("%s = %q, %v; want the refreshed content", k, raw, err)
				}
			}
		})
	}
}

func envOf(pairs []string) map[string]string {
	m := map[string]string{}
	for _, kv := range pairs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// TestNewAgentSignInRoundTrip: a sign-in run in a staging slot writes where that slot's
// environment points the CLI; HarvestStage finds it, and a lease of the harvested bundle
// puts it back where the CLI reads it. None of these logins is refreshed by the hub, and
// none reports an expiry (opencode and pi keep their per-provider OAuth tokens fresh
// themselves; an API key does not expire).
func TestNewAgentSignInRoundTrip(t *testing.T) {
	cases := []struct {
		provider string
		// authPath is where the CLI writes its login, given its slot environment.
		authPath func(env map[string]string) string
		login    string
	}{
		{"opencode", func(env map[string]string) string {
			return filepath.Join(env["XDG_DATA_HOME"], "opencode", "auth.json")
		}, `{"anthropic":{"type":"oauth","refresh":"r","access":"a","expires":1700000000000}}`},
		{"pi", func(env map[string]string) string {
			return filepath.Join(env["PI_CODING_AGENT_DIR"], "auth.json")
		}, `{"openai":{"type":"api_key","key":"sk-test"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			prov, ok := Get(tc.provider)
			if !ok {
				t.Fatalf("provider %s not registered", tc.provider)
			}
			stage := t.TempDir()
			env, _, err := prov.PrepareSlot(stage, &protocol.CredentialBundle{}, SlotOptions{PersistentDir: true})
			if err != nil {
				t.Fatalf("PrepareSlot(stage): %v", err)
			}
			p := tc.authPath(envOf(env))
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.login), 0o600); err != nil {
				t.Fatal(err)
			}
			bundle, exp, err := HarvestStage(prov, stage)
			if err != nil || bundle == nil {
				t.Fatalf("HarvestStage = %v, %v; want the staged login", bundle, err)
			}
			if exp != nil {
				t.Errorf("expiry = %v; want none", exp)
			}
			if CentralRefresh(tc.provider) {
				t.Errorf("CentralRefresh(%s) = true; the hub has no refresh for it", tc.provider)
			}
			if _, _, err := prov.Refresh(context.Background(), bundle); !errors.Is(err, ErrUnsupported) {
				t.Errorf("Refresh err = %v; want ErrUnsupported", err)
			}
			if why := SignInUnsupported(tc.provider); why != "" {
				t.Errorf("SignInUnsupported = %q; want sign-in supported", why)
			}

			slot := t.TempDir()
			leaseEnv, cleanup, err := prov.PrepareSlot(slot, prov.StripForLease(bundle), SlotOptions{})
			if err != nil {
				t.Fatalf("PrepareSlot(lease): %v", err)
			}
			defer cleanup()
			raw, err := os.ReadFile(tc.authPath(envOf(leaseEnv)))
			if err != nil || string(raw) != tc.login {
				t.Fatalf("leased login = %q, %v; want the harvested one where the CLI reads it", raw, err)
			}
		})
	}
}

// TestKiroSubscriptionsAreAPIKeys: kiro-cli keeps its browser sign-in in a database, so
// the hub refuses a Kiro browser sign-in up front, and a Kiro subscription's API key reaches
// the CLI as KIRO_API_KEY with KIRO_HOME isolated in the slot.
func TestKiroSubscriptionsAreAPIKeys(t *testing.T) {
	prov, _ := Get("kiro")
	if why := SignInUnsupported("kiro"); !strings.Contains(why, "KIRO_API_KEY") {
		t.Fatalf("SignInUnsupported(kiro) = %q; want it to point at an API key", why)
	}
	if _, _, err := HarvestStage(prov, t.TempDir()); err == nil || !strings.Contains(err.Error(), "API key") {
		t.Fatalf("HarvestStage err = %v; want the API-key explanation", err)
	}
	slot := t.TempDir()
	env, cleanup, err := prov.PrepareSlot(slot, &protocol.CredentialBundle{EnvVars: map[string]string{"KIRO_API_KEY": "ksk_test"}}, SlotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	m := envOf(env)
	if m["KIRO_API_KEY"] != "ksk_test" || m["KIRO_HOME"] != filepath.Join(slot, "kiro") {
		t.Fatalf("env = %v; want KIRO_API_KEY and KIRO_HOME=<slot>/kiro", m)
	}
}

// TestCentralRefreshIsTheHubsRefreshers: exactly the providers with a hub-side OAuth
// refresh are marked refreshable when harvested.
func TestCentralRefreshIsTheHubsRefreshers(t *testing.T) {
	want := map[string]bool{"claude": true, "codex": true, "agy": true}
	for _, id := range All() {
		if got := CentralRefresh(id); got != want[id] {
			t.Errorf("CentralRefresh(%s) = %v, want %v", id, got, want[id])
		}
	}
}

// agyTokenJSON is an Antigravity sign-in file for email, as the CLI writes it.
func agyTokenJSON(email string) string {
	return `{"token":{"access_token":"ya29.t","token_type":"Bearer","refresh_token":"1//rt","expiry":"2026-12-09T05:00:00Z","expires_in":3599},"auth_method":"oauth","id_token_email":"` + email + `"}`
}

// Antigravity keeps the user's home when the subscription is this machine's own
// sign-in, and runs in the slot for another account, a key while the machine is signed
// in, and a sign-in staging slot.
func TestAgySlotHomeOnlyWhenNeeded(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	own := filepath.Join(userHome, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	signIn := func(email string) *protocol.CredentialBundle {
		return &protocol.CredentialBundle{Files: map[string][]byte{agyOAuthTokenKey: []byte(agyTokenJSON(email))}}
	}
	key := &protocol.CredentialBundle{EnvVars: map[string]string{"GEMINI_API_KEY": "AIza-0123456789abcdef"}}
	slotHome := func(b *protocol.CredentialBundle) bool {
		t.Helper()
		slot := t.TempDir()
		env, cleanup, err := (&AgyProvider{}).PrepareSlot(slot, b, SlotOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		m := envOf(env)
		return m["HOME"] == filepath.Join(slot, "xdg") && m["USERPROFILE"] == filepath.Join(slot, "xdg")
	}

	// This machine's Antigravity is not signed in.
	if !slotHome(signIn("dev@example.com")) {
		t.Fatal("a sign-in on a machine without its own ran in the user's home")
	}
	if slotHome(key) {
		t.Fatal("an API key on a machine without a sign-in moved the home")
	}
	if !slotHome(&protocol.CredentialBundle{}) {
		t.Fatal("a sign-in staging slot ran in the user's home")
	}

	// It is signed in as dev@example.com.
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte(agyTokenJSON("Dev@Example.com")), 0o600); err != nil {
		t.Fatal(err)
	}
	if slotHome(signIn("dev@example.com")) {
		t.Fatal("the machine's own account was moved out of the user's home")
	}
	if !slotHome(signIn("other@example.com")) {
		t.Fatal("another account ran in the user's home, where the machine's sign-in would win")
	}
	if !slotHome(key) {
		t.Fatal("an API key ran in the user's home, where the machine's sign-in would win")
	}
}
