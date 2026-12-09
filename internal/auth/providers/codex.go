package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// CodexProvider implements CredentialProvider for OpenAI Codex CLI (`codex`).
type CodexProvider struct {
	TokenURL   string
	HTTPClient *http.Client
	ClientID   string
}

const defaultCodexTokenURL = "https://auth.openai.com/oauth/token"

func (p *CodexProvider) ProviderID() string { return "codex" }

func (p *CodexProvider) Harvest(userHome string) (*protocol.CredentialBundle, *time.Time, error) {
	bundle := &protocol.CredentialBundle{Files: map[string][]byte{}}

	for _, ap := range []string{
		filepath.Join(userHome, ".codex", "auth.json"),
		filepath.Join(userHome, "auth.json"),
	} {
		if data, ok, err := readFileIfExists(ap); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["auth.json"] = data
			break
		}
	}
	for _, cp := range []string{
		filepath.Join(userHome, ".codex", "config.toml"),
		filepath.Join(userHome, "config.toml"),
	} {
		if data, ok, err := readFileIfExists(cp); err == nil && ok && len(bytes.TrimSpace(data)) > 0 {
			bundle.Files["config.toml"] = data
			break
		}
	}

	if len(bundle.Files) == 0 {
		return nil, nil, errors.New("no codex credentials found in " + userHome)
	}
	exp := parseCodexExpiresAt(bundle.Files["auth.json"])
	return bundle, exp, nil
}

func (p *CodexProvider) PrepareSlot(slotDir string, bundle *protocol.CredentialBundle, opts SlotOptions) ([]string, func(), error) {
	codexDir := AuthBaseDir(p.ProviderID(), slotDir)
	authFiles, err := materializeAuth(codexDir, bundle.Files)
	if err != nil {
		return nil, func() {}, err
	}
	if err := materializeOverlay(codexDir, opts.Overlay); err != nil {
		makeCleanup(slotDir, authFiles, opts.PersistentDir)()
		return nil, func() {}, err
	}
	env := buildEnvOverrides(
		[]string{"OPENAI_API_KEY", "CODEX_HOME"},
		map[string]string{"CODEX_HOME": codexDir},
		bundle.EnvVars,
	)
	return env, makeCleanup(slotDir, authFiles, opts.PersistentDir), nil
}

func (p *CodexProvider) StripForLease(bundle *protocol.CredentialBundle) *protocol.CredentialBundle {
	cp := cloneBundle(bundle)
	raw, ok := cp.Files["auth.json"]
	if !ok {
		return cp
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return cp
	}
	if tokens, ok := doc["tokens"].(map[string]any); ok {
		// Codex CLI's Rust TokenData requires refresh_token as a non-optional String;
		// deleting the key causes serde to reject auth.json and report logged out.
		tokens["refresh_token"] = ""
		if updated, err := json.Marshal(doc); err == nil {
			cp.Files["auth.json"] = updated
		}
	}
	return cp
}

func (p *CodexProvider) Refresh(ctx context.Context, bundle *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	if bundle == nil {
		return nil, nil, ErrUnsupported
	}
	raw, ok := bundle.Files["auth.json"]
	if !ok {
		return nil, nil, ErrUnsupported
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, ErrUnsupported
	}
	tokens, ok := doc["tokens"].(map[string]any)
	if !ok {
		return nil, nil, ErrUnsupported
	}
	refreshToken, _ := tokens["refresh_token"].(string)
	if strings.TrimSpace(refreshToken) == "" {
		return nil, nil, ErrUnsupported
	}

	tokenURL := p.TokenURL
	if tokenURL == "" {
		tokenURL = defaultCodexTokenURL
	}
	tokenResp, err := refreshJSON(ctx, p.HTTPClient, "codex", tokenURL, refreshToken, p.ClientID)
	if err != nil {
		return nil, nil, err
	}

	tokens["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		tokens["refresh_token"] = tokenResp.RefreshToken
	}
	if tokenResp.IDToken != "" {
		tokens["id_token"] = tokenResp.IDToken
	}
	doc["tokens"] = tokens
	doc["last_refresh"] = time.Now().UTC().Format(time.RFC3339)

	exp := tokenResp.expiresAt()
	if exp == nil {
		exp = parseJWTExp(tokenResp.AccessToken)
	}
	updatedRaw, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	out := cloneBundle(bundle)
	out.Files["auth.json"] = updatedRaw
	return out, exp, nil
}

func parseCodexExpiresAt(raw []byte) *time.Time {
	if len(raw) == 0 {
		return nil
	}
	var doc struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	return parseJWTExp(doc.Tokens.AccessToken)
}

func parseJWTExp(tok string) *time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return nil
	}
	t := time.Unix(claims.Exp, 0).UTC()
	return &t
}
