package providers

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
)

// agyOAuthTokenKey is where an Antigravity Google sign-in sits in a bundle: the same
// path under the home it is read from, <home>/.gemini/antigravity-cli/antigravity-oauth-token.
const agyOAuthTokenKey = ".gemini/antigravity-cli/antigravity-oauth-token"

// agyOAuthToken is Antigravity's sign-in file: the Google OAuth token it refreshes
// itself (with its own client, which the file does not name, so the hub cannot) and the
// account it belongs to.
type agyOAuthToken struct {
	Token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Expiry       string `json:"expiry"`
	} `json:"token"`
	AuthMethod   string `json:"auth_method"`
	IDTokenEmail string `json:"id_token_email"`
}

func parseAgyOAuthToken(raw []byte) (agyOAuthToken, bool) {
	var t agyOAuthToken
	if len(raw) == 0 || json.Unmarshal(raw, &t) != nil {
		return agyOAuthToken{}, false
	}
	return t, true
}

// signedIn reports whether the file holds a token Antigravity can use or renew.
func (t agyOAuthToken) signedIn() bool {
	return strings.TrimSpace(t.Token.RefreshToken) != "" || strings.TrimSpace(t.Token.AccessToken) != ""
}

func (t agyOAuthToken) email() string { return strings.TrimSpace(t.IDTokenEmail) }

// agyMachineAccount is the account this machine's own Antigravity is signed in as (its
// real home's sign-in file), "" when it is not signed in.
func agyMachineAccount() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	raw, ok, err := readFileIfExists(filepath.Join(home, filepath.FromSlash(agyOAuthTokenKey)))
	if err != nil || !ok {
		return ""
	}
	if t, ok := parseAgyOAuthToken(raw); ok && t.signedIn() {
		return t.email()
	}
	return ""
}
