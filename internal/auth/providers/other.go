package providers

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// CopilotProvider implements CredentialProvider for GitHub Copilot CLI (`copilot` / `gh`).
type CopilotProvider struct{}

func (p *CopilotProvider) ProviderID() string { return "copilot" }

func (p *CopilotProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}

	for _, hp := range []string{
		filepath.Join(userHome, ".config", "gh", "hosts.yml"),
		filepath.Join(userHome, "AppData", "Roaming", "GitHub CLI", "hosts.yml"),
		filepath.Join(userHome, "gh", "hosts.yml"),
		filepath.Join(userHome, "hosts.yml"),
	} {
		if data, ok, err := readFileIfExists(hp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["gh/hosts.yml"] = data
			break
		}
	}
	for _, cp := range []string{
		filepath.Join(userHome, ".copilot", "config.json"),
		filepath.Join(userHome, "copilot", "config.json"),
	} {
		if data, ok, err := readFileIfExists(cp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["copilot/config.json"] = data
			break
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no copilot/gh credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *CopilotProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	authFiles, err := materializeAuth(AuthBaseDir(p.ProviderID(), slotDir), bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(slotDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_HOME", "GH_CONFIG_DIR"},
		map[string]string{
			"GH_CONFIG_DIR": filepath.Join(slotDir, "gh"),
			"COPILOT_HOME":  filepath.Join(slotDir, "copilot"),
		},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *CopilotProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *CopilotProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// GrokProvider implements CredentialProvider for Grok CLI (`grok`).
type GrokProvider struct{}

func (p *GrokProvider) ProviderID() string { return "grok" }

func (p *GrokProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	candidates := []string{"auth.json", "credentials.json", "config.json"}
	for _, name := range candidates {
		for _, base := range []string{filepath.Join(userHome, ".grok"), userHome} {
			if data, ok, err := readFileIfExists(filepath.Join(base, name)); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
				bundle.Files[name] = data
				break
			}
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no grok credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *GrokProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	grokDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(grokDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(grokDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"XAI_API_KEY", "GROK_HOME"},
		map[string]string{"GROK_HOME": grokDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *GrokProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *GrokProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// MockProvider is the mock engine's subscription (syred --enable-mock-driver, e2e): no
// files, only the bundle's env (SYRE_MOCK_ACCOUNT names the scripted account).
type MockProvider struct{}

func (p *MockProvider) ProviderID() string { return "mock" }

func (p *MockProvider) Harvest(string) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, errors.New("the mock engine has no login to import")
}

// PrepareSlot points the mock engine at its slot folder (SYRE_MOCK_HOME), where it keeps
// its conversations as a real agent CLI does in its config folder.
func (p *MockProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, _ SlotOptions) ([]string, func(), error) {
	return buildEnvOverrides(nil, map[string]string{MockHomeEnv: ConfigDir("mock", slotDir)}, bundle.EnvVars), func() {}, nil
}

// MockHomeEnv names the mock engine's config folder in its account's environment.
const MockHomeEnv = "SYRE_MOCK_HOME"

func (p *MockProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *MockProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// AgyProvider implements CredentialProvider for Antigravity CLI (`agy`).
type AgyProvider struct {
	// TokenURL overrides Google's OAuth2 token endpoint in tests.
	TokenURL string
	// HTTPClient overrides http.DefaultClient in tests.
	HTTPClient *http.Client
}

const defaultGoogleTokenURL = "https://oauth2.googleapis.com/token"

func (p *AgyProvider) ProviderID() string { return "agy" }

func (p *AgyProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, tp := range []string{
		filepath.Join(userHome, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(userHome, "antigravity-cli", "antigravity-oauth-token"),
		filepath.Join(userHome, "antigravity-oauth-token"),
	} {
		if data, ok, err := readFileIfExists(tp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files[agyOAuthTokenKey] = data
			break
		}
	}
	for _, ap := range []string{
		filepath.Join(userHome, ".config", "gcloud", "application_default_credentials.json"),
		filepath.Join(userHome, "gcloud", "application_default_credentials.json"),
	} {
		if data, ok, err := readFileIfExists(ap); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["gcloud/application_default_credentials.json"] = data
			break
		}
	}
	for _, name := range []string{"credentials.json", "auth.json"} {
		for _, base := range []string{filepath.Join(userHome, ".config", "agy"), filepath.Join(userHome, "agy"), userHome} {
			if data, ok, err := readFileIfExists(filepath.Join(base, name)); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
				bundle.Files["agy/"+name] = data
				break
			}
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no agy credentials found in " + userHome)
	}
	// Antigravity shares ~/.gemini: google_accounts.json names the signed-in account
	// (no secret; it only names the subscription, BundleAccount).
	if data, ok, err := readFileIfExists(filepath.Join(userHome, ".gemini", "google_accounts.json")); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
		bundle.Files["gemini/google_accounts.json"] = data
	}
	exp := parseAgyExpiresAt(bundle)
	return bundle, exp, nil
}

func (p *AgyProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	xdgDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(xdgDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(xdgDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	baseEnv := map[string]string{"XDG_CONFIG_HOME": xdgDir}
	if agyNeedsSlotHome(bundle) {
		// Antigravity reads its sign-in only from <home>/.gemini/antigravity-cli (the
		// OS home: USERPROFILE on Windows, HOME elsewhere; no variable of its own moves
		// it), so a subscription other than this machine's own sign-in runs with the slot
		// as its home. Its git commands keep the user's global config all the same.
		baseEnv["HOME"], baseEnv["USERPROFILE"] = xdgDir, xdgDir
		if gc := userGitConfig(); gc != "" {
			baseEnv["GIT_CONFIG_GLOBAL"] = gc
		}
	}
	if _, ok := bundle.Files["gcloud/application_default_credentials.json"]; ok {
		baseEnv["GOOGLE_APPLICATION_CREDENTIALS"] = filepath.Join(xdgDir, "gcloud", "application_default_credentials.json")
	}
	env := buildEnvOverrides(
		[]string{"GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"},
		baseEnv,
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *AgyProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *AgyProvider) Refresh(ctx context.Context, bundle *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	if bundle == nil {
		return nil, nil, ErrUnsupported
	}
	// Locate a Google OAuth2 authorized_user document (gcloud ADC or agy/credentials.json).
	var (
		fileKey string
		doc     map[string]any
	)
	for _, k := range []string{"gcloud/application_default_credentials.json", filepath.Join("agy", "credentials.json"), "agy/credentials.json", filepath.Join("agy", "auth.json"), "agy/auth.json"} {
		raw, ok := bundle.Files[k]
		if !ok || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var candidate map[string]any
		if err := json.Unmarshal(raw, &candidate); err != nil {
			continue
		}
		rt, _ := candidate["refresh_token"].(string)
		cid, _ := candidate["client_id"].(string)
		if strings.TrimSpace(rt) != "" && strings.TrimSpace(cid) != "" {
			fileKey = k
			doc = candidate
			break
		}
	}
	if fileKey == "" || doc == nil {
		return nil, nil, ErrUnsupported
	}
	refreshToken, _ := doc["refresh_token"].(string)
	clientID, _ := doc["client_id"].(string)
	clientSecret, _ := doc["client_secret"].(string)

	tokenURL := p.TokenURL
	if tokenURL == "" {
		tokenURL = defaultGoogleTokenURL
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("agy oauth refresh request: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, refreshStatusError("agy", resp.StatusCode, respBody)
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(respBody, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return nil, nil, fmt.Errorf("agy oauth refresh: invalid response")
	}
	doc["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		doc["refresh_token"] = tokenResp.RefreshToken
	}
	var exp *time.Time
	if tokenResp.ExpiresIn > 0 {
		t := time.Now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		exp = &t
		doc["expiry"] = t.Format(time.RFC3339)
	}
	updatedRaw, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	out := cloneBundle(bundle)
	out.Files[fileKey] = updatedRaw
	return out, exp, nil
}

func parseAgyExpiresAt(bundle *protocol.CredentialBundle) *time.Time {
	if bundle == nil {
		return nil
	}
	for _, raw := range bundle.Files {
		var doc struct {
			Expiry    string `json:"expiry"`
			ExpiresAt int64  `json:"expires_at"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		if doc.Expiry != "" {
			if t, err := time.Parse(time.RFC3339, doc.Expiry); err == nil {
				u := t.UTC()
				return &u
			}
		}
		if doc.ExpiresAt > 0 {
			u := time.Unix(doc.ExpiresAt, 0).UTC()
			return &u
		}
	}
	return nil
}

// MuseProvider implements CredentialProvider for Muse CLI (`muse`).
type MuseProvider struct{}

func (p *MuseProvider) ProviderID() string { return "muse" }

func (p *MuseProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, mp := range []string{
		filepath.Join(userHome, ".config", "muse", "auth.json"),
		filepath.Join(userHome, "muse", "auth.json"),
		filepath.Join(userHome, "auth.json"),
	} {
		if data, ok, err := readFileIfExists(mp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["auth.json"] = data
			break
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no muse credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *MuseProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	museDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(museDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(museDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"META_API_KEY", "MUSE_AUTH_PATH"},
		map[string]string{"MUSE_AUTH_PATH": filepath.Join(museDir, "auth.json")},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *MuseProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *MuseProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// OpenCodeProvider implements CredentialProvider for OpenCode CLI (`opencode`).
type OpenCodeProvider struct{}

func (p *OpenCodeProvider) ProviderID() string { return "opencode" }

func (p *OpenCodeProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, ap := range []string{
		filepath.Join(userHome, ".local", "share", "opencode", "auth.json"),
		filepath.Join(userHome, "data", "opencode", "auth.json"), // a slot's XDG_DATA_HOME
		filepath.Join(userHome, "opencode", "auth.json"),
		filepath.Join(userHome, "auth.json"),
	} {
		if data, ok, err := readFileIfExists(ap); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["data/opencode/auth.json"] = data
			break
		}
	}
	for _, cp := range []string{
		filepath.Join(userHome, ".config", "opencode", "opencode.json"),
		filepath.Join(userHome, "config", "opencode", "opencode.json"), // a slot's XDG_CONFIG_HOME
		filepath.Join(userHome, "opencode", "opencode.json"),
	} {
		if data, ok, err := readFileIfExists(cp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["config/opencode/opencode.json"] = data
			break
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no opencode credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *OpenCodeProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	authFiles, err := materializeAuth(AuthBaseDir(p.ProviderID(), slotDir), bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	cfgDir := ConfigDir(p.ProviderID(), slotDir)
	if err := materializeOverlay(cfgDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"},
		map[string]string{
			"XDG_CONFIG_HOME": filepath.Join(slotDir, "config"),
			"XDG_DATA_HOME":   filepath.Join(slotDir, "data"),
		},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *OpenCodeProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *OpenCodeProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// KiroProvider implements CredentialProvider for Kiro CLI (`kiro-cli`).
//
// A Kiro subscription is an API key (KIRO_API_KEY, Kiro Pro and up). The
// CLI's browser sign-in can't be harvested: kiro-cli 3.9 keeps it as rows of the auth_kv
// table in data.sqlite3 under its XDG data folder, next to chat history and settings, and
// refreshes it in place, so there is no credential file to copy. KIRO_HOME (sessions,
// settings, agents, MCP config) still isolates a slot. Kiro documents that a machine's
// own browser sign-in takes precedence over KIRO_API_KEY.
type KiroProvider struct{}

func (p *KiroProvider) ProviderID() string { return "kiro" }

// kiroNoFileLogin is why a Kiro sign-in can't be kept as a subscription.
const kiroNoFileLogin = "Kiro keeps its sign-in in its own database, not in a file Syre can copy; add a Kiro subscription with an API key (KIRO_API_KEY) instead"

func (p *KiroProvider) Harvest(string) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, fmt.Errorf("kiro sign-in not harvested: %s", kiroNoFileLogin)
}

func (p *KiroProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	kiroDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(kiroDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(kiroDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"KIRO_API_KEY", "KIRO_HOME"},
		map[string]string{"KIRO_HOME": kiroDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *KiroProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *KiroProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// PiProvider implements CredentialProvider for Pi CLI (`pi`).
type PiProvider struct{}

func (p *PiProvider) ProviderID() string { return "pi" }

func (p *PiProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}
	for _, name := range []string{"auth.json", "models.json", "settings.json"} {
		for _, base := range []string{filepath.Join(userHome, ".pi", "agent"), filepath.Join(userHome, "pi"), userHome} {
			if data, ok, err := readFileIfExists(filepath.Join(base, name)); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
				bundle.Files[name] = data
				break
			}
		}
	}
	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no pi credentials found in " + userHome)
	}
	return bundle, nil, nil
}

func (p *PiProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	piDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(piDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(piDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"PI_CODING_AGENT_DIR"},
		map[string]string{"PI_CODING_AGENT_DIR": piDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *PiProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	return cloneBundle(bundle)
}

func (p *PiProvider) Refresh(context.Context, *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, ErrUnsupported
}

// userGitConfig is the user's global git config file, for an agent run with another
// home: $GIT_CONFIG_GLOBAL, else ~/.gitconfig, else $XDG_CONFIG_HOME/git/config (or
// ~/.config/git/config); "" when there is none.
func userGitConfig() string {
	if v := os.Getenv("GIT_CONFIG_GLOBAL"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	for _, p := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config")} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// agyNeedsSlotHome reports whether an Antigravity run of bundle needs the slot as its
// home rather than the user's. Antigravity reads its Google sign-in only from
// <home>/.gemini/antigravity-cli, so:
//
//   - a sign-in that is this machine's own account (one person's machine, the
//     subscription detected from it) runs in the real home, where its conversations,
//     and every tool it runs, stay where the user keeps them;
//   - a sign-in for another account runs in the slot, which holds it;
//   - a bundle with no sign-in (an API key, a sign-in staging slot) runs in the slot
//     when this machine's Antigravity is signed in, so that sign-in can't win over the
//     key, and a staging slot always, where the CLI writes its new login.
func agyNeedsSlotHome(bundle *protocol.CredentialBundle) bool {
	own := agyMachineAccount()
	if bundle == nil || len(bundle.Files) == 0 && len(bundle.EnvVars) == 0 {
		return true
	}
	if tok, ok := parseAgyOAuthToken(bundle.Files[agyOAuthTokenKey]); ok && tok.signedIn() {
		return own == "" || !strings.EqualFold(own, tok.email())
	}
	return own != ""
}
