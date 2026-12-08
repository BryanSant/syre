package providers

import (
	"encoding/base64"
	"encoding/json/v2"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// BundleAccount is the account a harvested sign-in belongs to, as the agent's own files
// in it record it: claude's .claude.json (oauthAccount.emailAddress), codex's auth.json
// (the email of its id_token, else its account id). "" when the bundle doesn't say.
func BundleAccount(provider string, b *protocol.CredentialBundle) string {
	if b == nil {
		return ""
	}
	switch provider {
	case "claude":
		var cj struct {
			OAuthAccount struct {
				EmailAddress string `json:"emailAddress"`
			} `json:"oauthAccount"`
		}
		if json.Unmarshal(b.Files[".claude.json"], &cj) == nil {
			return strings.TrimSpace(cj.OAuthAccount.EmailAddress)
		}
	case "codex":
		var auth struct {
			Tokens struct {
				IDToken   string `json:"id_token"`
				AccountID string `json:"account_id"`
			} `json:"tokens"`
		}
		if json.Unmarshal(b.Files["auth.json"], &auth) != nil {
			return ""
		}
		if email := jwtEmail(auth.Tokens.IDToken); email != "" {
			return email
		}
		return strings.TrimSpace(auth.Tokens.AccountID)
	}
	return ""
}

// BundleSignedIn reports whether a harvested bundle holds a sign-in, not just an agent's
// settings: claude's companion .claude.json alone signs nothing in.
func BundleSignedIn(provider string, b *protocol.CredentialBundle) bool {
	if b == nil || len(b.Files) == 0 && len(b.EnvVars) == 0 {
		return false
	}
	if provider == "claude" {
		_, ok := b.Files[".credentials.json"]
		return ok
	}
	return true
}

// jwtEmail is the email claim of a JWT's payload (not verified: it only names the
// account), "" when there is none.
func jwtEmail(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	return strings.TrimSpace(claims.Email)
}
