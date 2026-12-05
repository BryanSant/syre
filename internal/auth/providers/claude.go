package providers

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
)

// ClaudeProvider implements CredentialProvider for Claude Code (`claude`).
type ClaudeProvider struct {
	// TokenURL overrides Anthropic's OAuth token refresh endpoint in tests.
	TokenURL string
	// HTTPClient overrides http.DefaultClient in tests.
	HTTPClient *http.Client
	// ClientID overrides Claude Code's OAuth client ID if needed.
	ClientID string
}

const defaultClaudeTokenURL = "https://console.anthropic.com/v1/oauth/token"

func (p *ClaudeProvider) ProviderID() string { return "claude" }

func (p *ClaudeProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}

	// Support either userHome (~/.claude/...) or a direct staging dir containing .credentials.json.
	credPaths := []string{
		filepath.Join(userHome, ".claude", ".credentials.json"),
		filepath.Join(userHome, ".credentials.json"),
	}
	for _, cp := range credPaths {
		if data, ok, err := readFileIfExists(cp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files[".credentials.json"] = data
			break
		}
	}

	// On macOS, export from Keychain if no file-backed .credentials.json was found.
	if _, ok := bundle.Files[".credentials.json"]; !ok && runtime.GOOS == "darwin" {
		if out, err := executil.Command("security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output(); err == nil {
			trimmed := bytes.TrimSpace(out)
			if len(trimmed) > 0 {
				bundle.Files[".credentials.json"] = trimmed
			}
		}
	}

	// Optional ~/.claude.json companion metadata file.
	for _, cj := range []string{
		filepath.Join(userHome, ".claude", ".claude.json"),
		filepath.Join(userHome, ".claude.json"),
	} {
		if data, ok, err := readFileIfExists(cj); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files[".claude.json"] = data
			break
		}
	}

	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no claude credentials found in " + userHome)
	}

	exp := parseClaudeExpiresAt(bundle.Files[".credentials.json"])
	return bundle, exp, nil
}

func (p *ClaudeProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	claudeDir := filepath.Join(slotDir, "claude")
	authFiles, err := materializeAuth(claudeDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(claudeDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR"},
		map[string]string{"CLAUDE_CONFIG_DIR": claudeDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *ClaudeProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	cp := cloneBundle(bundle)
	raw, ok := cp.Files[".credentials.json"]
	if !ok {
		return cp
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return cp
	}
	if oauth, ok := doc["claudeAiOauth"].(map[string]any); ok {
		delete(oauth, "refreshToken")
		if updated, err := json.Marshal(doc); err == nil {
			cp.Files[".credentials.json"] = updated
		}
	}
	return cp
}

func (p *ClaudeProvider) Refresh(ctx context.Context, bundle *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	if bundle == nil {
		return nil, nil, ErrUnsupported
	}
	raw, ok := bundle.Files[".credentials.json"]
	if !ok {
		return nil, nil, ErrUnsupported
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, ErrUnsupported
	}
	oauth, ok := doc["claudeAiOauth"].(map[string]any)
	if !ok {
		return nil, nil, ErrUnsupported
	}
	refreshToken, _ := oauth["refreshToken"].(string)
	if strings.TrimSpace(refreshToken) == "" {
		return nil, nil, ErrUnsupported
	}

	tokenURL := p.TokenURL
	if tokenURL == "" {
		tokenURL = defaultClaudeTokenURL
	}
	reqPayload := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	}
	if p.ClientID != "" {
		reqPayload["client_id"] = p.ClientID
	}
	bodyBytes, _ := json.Marshal(reqPayload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("claude oauth refresh request: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("claude oauth refresh failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(respBody, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return nil, nil, fmt.Errorf("claude oauth refresh: invalid response")
	}

	oauth["accessToken"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		oauth["refreshToken"] = tokenResp.RefreshToken
	}
	var exp *time.Time
	if tokenResp.ExpiresIn > 0 {
		t := time.Now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		exp = &t
		oauth["expiresAt"] = t.UnixMilli()
	}
	doc["claudeAiOauth"] = oauth
	updatedRaw, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}

	out := cloneBundle(bundle)
	out.Files[".credentials.json"] = updatedRaw
	return out, exp, nil
}

func parseClaudeExpiresAt(raw []byte) *time.Time {
	if len(raw) == 0 {
		return nil
	}
	var doc struct {
		ClaudeAiOauth struct {
			ExpiresAt int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.ClaudeAiOauth.ExpiresAt <= 0 {
		return nil
	}
	t := time.UnixMilli(doc.ClaudeAiOauth.ExpiresAt).UTC()
	return &t
}
