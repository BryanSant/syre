package providers

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// BundleAccount is the account a harvested sign-in belongs to, as the agent's own files
// in it record it ("" when they don't say), so the same account signed in on two
// machines is one subscription:
//
//   - claude: .claude.json oauthAccount.emailAddress
//   - codex: auth.json, its id_token's email, else tokens.account_id
//   - copilot: copilot/config.json lastLoggedInUser (else loggedInUsers), else gh's
//     hosts.yml github.com user
//   - grok: auth.json, each sign-in's email
//   - agy: ~/.gemini/google_accounts.json active (Antigravity shares it), else gcloud's
//     application_default_credentials.json account, else its own files
//   - muse, opencode, pi and any other: the first email, login or account field, or an
//     id_token's email, in its files
//   - else an API key, by its last four characters ("key …ab12")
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
		if json.Unmarshal(b.Files[".claude.json"], &cj) == nil && strings.TrimSpace(cj.OAuthAccount.EmailAddress) != "" {
			return strings.TrimSpace(cj.OAuthAccount.EmailAddress)
		}
	case "codex":
		var auth struct {
			APIKey string `json:"OPENAI_API_KEY"`
			Tokens struct {
				IDToken   string `json:"id_token"`
				AccountID string `json:"account_id"`
			} `json:"tokens"`
		}
		if json.Unmarshal(b.Files["auth.json"], &auth) == nil {
			if email := jwtEmail(auth.Tokens.IDToken); email != "" {
				return email
			}
			if id := strings.TrimSpace(auth.Tokens.AccountID); id != "" {
				return id
			}
			if len(strings.TrimSpace(auth.APIKey)) >= minKeyLen {
				return keyName(auth.APIKey)
			}
		}
	case "copilot":
		if login := copilotLogin(b.Files["copilot/config.json"]); login != "" {
			return login
		}
		if user := ghHostsUser(b.Files["gh/hosts.yml"]); user != "" {
			return user
		}
	case "grok":
		var auth map[string]struct {
			Email string `json:"email"`
		}
		if json.Unmarshal(b.Files["auth.json"], &auth) == nil {
			for _, k := range slices.Sorted(mapKeys(auth)) {
				if e := strings.TrimSpace(auth[k].Email); e != "" {
					return e
				}
			}
		}
	case "agy":
		var agyTok struct {
			IDTokenEmail string `json:"id_token_email"`
		}
		if json.Unmarshal(b.Files[".gemini/antigravity-cli/antigravity-oauth-token"], &agyTok) == nil && strings.TrimSpace(agyTok.IDTokenEmail) != "" {
			return strings.TrimSpace(agyTok.IDTokenEmail)
		}
		var accounts struct {
			Active string `json:"active"`
		}
		if json.Unmarshal(b.Files["gemini/google_accounts.json"], &accounts) == nil && strings.TrimSpace(accounts.Active) != "" {
			return strings.TrimSpace(accounts.Active)
		}
		var adc struct {
			Account string `json:"account"`
		}
		if json.Unmarshal(b.Files["gcloud/application_default_credentials.json"], &adc) == nil && strings.TrimSpace(adc.Account) != "" {
			return strings.TrimSpace(adc.Account)
		}
	}
	for _, name := range slices.Sorted(mapKeys(b.Files)) {
		if a := accountIn(b.Files[name]); a != "" {
			return a
		}
	}
	// No account named: an API key names itself by its last characters, as consoles show
	// it, so the same key on two machines is one subscription.
	for _, name := range slices.Sorted(mapKeys(b.Files)) {
		if k := apiKeyIn(b.Files[name]); k != "" {
			return keyName(k)
		}
	}
	for _, k := range slices.Sorted(mapKeys(b.EnvVars)) {
		if isCredEnvKey(k) && len(strings.TrimSpace(b.EnvVars[k])) >= minKeyLen {
			return keyName(b.EnvVars[k])
		}
	}
	return ""
}

func isCredEnvKey(k string) bool {
	return strings.HasSuffix(k, "_API_KEY") || k == "COPILOT_GITHUB_TOKEN" || k == "CLAUDE_CODE_OAUTH_TOKEN"
}

func hasEnvCred(env map[string]string) bool {
	for k, v := range env {
		if isCredEnvKey(k) && len(strings.TrimSpace(v)) >= minKeyLen {
			return true
		}
	}
	return false
}

// minKeyLen is the shortest value taken for an API key.
const minKeyLen = 16

// keyName names an API key by its last four characters.
func keyName(key string) string {
	key = strings.TrimSpace(key)
	return "key …" + key[len(key)-4:]
}

// apiKeyIn is the first API key a JSON file holds ("key", "api_key", "apiKey" fields).
func apiKeyIn(raw []byte) string {
	var v any
	if json.Unmarshal(stripLineComments(raw), &v) != nil {
		return ""
	}
	return findAPIKey(v, 0)
}

func findAPIKey(v any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		for _, k := range []string{"key", "api_key", "apiKey"} {
			if s, ok := t[k].(string); ok && len(strings.TrimSpace(s)) >= minKeyLen {
				return strings.TrimSpace(s)
			}
		}
		for _, k := range slices.Sorted(mapKeys(t)) {
			if a := findAPIKey(t[k], depth+1); a != "" {
				return a
			}
		}
	case []any:
		for _, x := range t {
			if a := findAPIKey(x, depth+1); a != "" {
				return a
			}
		}
	}
	return ""
}

// BundleSignedIn reports whether a harvested bundle holds a sign-in, not just an agent's
// settings or an empty store: claude's .claude.json alone, copilot's config.json with no
// logged-in user, an empty auth.json ({}), sign nothing in.
func BundleSignedIn(provider string, b *protocol.CredentialBundle) bool {
	if b == nil || len(b.Files) == 0 && len(b.EnvVars) == 0 {
		return false
	}
	if hasEnvCred(b.EnvVars) {
		return true
	}
	switch provider {
	case "claude":
		return nonEmptyJSON(b.Files[".credentials.json"])
	case "codex", "grok", "pi":
		return nonEmptyJSON(b.Files["auth.json"])
	case "muse":
		var auth struct {
			Providers map[string]any `json:"providers"`
		}
		return json.Unmarshal(b.Files["auth.json"], &auth) == nil && len(auth.Providers) > 0
	case "opencode":
		return nonEmptyJSON(b.Files["data/opencode/auth.json"])
	case "copilot":
		return copilotLogin(b.Files["copilot/config.json"]) != "" || ghHostsUser(b.Files["gh/hosts.yml"]) != ""
	case "agy":
		if raw, ok := b.Files[".gemini/antigravity-cli/antigravity-oauth-token"]; ok {
			var tok struct {
				Token string `json:"token"`
			}
			if json.Unmarshal(raw, &tok) == nil && strings.TrimSpace(tok.Token) != "" {
				return true
			}
		}
		for _, k := range []string{"gcloud/application_default_credentials.json", "agy/credentials.json", "agy/auth.json"} {
			if nonEmptyJSON(b.Files[k]) {
				return true
			}
		}
		return false
	}
	return true
}

// nonEmptyJSON reports whether raw is a JSON object with at least one field.
func nonEmptyJSON(raw []byte) bool {
	var m map[string]any
	return json.Unmarshal(stripLineComments(raw), &m) == nil && len(m) > 0
}

// copilotLogin is the signed-in user of copilot's config.json (JSON with // comment
// lines): "login", or "login@host" for a host other than github.com.
func copilotLogin(raw []byte) string {
	var cfg struct {
		Last  copilotUser   `json:"lastLoggedInUser"`
		Users []copilotUser `json:"loggedInUsers"`
	}
	if json.Unmarshal(stripLineComments(raw), &cfg) != nil {
		return ""
	}
	if u := cfg.Last.String(); u != "" {
		return u
	}
	for _, u := range cfg.Users {
		if s := u.String(); s != "" {
			return s
		}
	}
	return ""
}

type copilotUser struct {
	Host  string `json:"host"`
	Login string `json:"login"`
}

func (u copilotUser) String() string {
	login := strings.TrimSpace(u.Login)
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(u.Host), "https://"), "http://"), "/")
	if login == "" || host == "" || host == "github.com" {
		return login
	}
	return login + "@" + host
}

// ghHostsUser is the active user gh's hosts.yml names for github.com.
func ghHostsUser(raw []byte) string {
	inGitHub := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inGitHub = strings.TrimSuffix(trimmed, ":") == "github.com"
			continue
		}
		if !inGitHub || len(line)-len(strings.TrimLeft(line, " \t")) > 4 {
			continue // users: lists every account; user: is the active one
		}
		if v, ok := strings.CutPrefix(trimmed, "user:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// accountKeys are the fields that name an account, in the order they are trusted.
var accountKeys = []string{"email", "emailAddress", "user_email", "userEmail", "login", "account", "username"}

// accountIn is the first account a JSON file names: an email-like value of an account
// field, else any such value, else an id_token's email (depth-first, keys sorted).
func accountIn(raw []byte) string {
	var v any
	if json.Unmarshal(stripLineComments(raw), &v) != nil {
		return ""
	}
	if a := findAccount(v, true, 0); a != "" {
		return a
	}
	return findAccount(v, false, 0)
}

func findAccount(v any, emailOnly bool, depth int) string {
	if depth > 6 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		for _, k := range accountKeys {
			if s, ok := t[k].(string); ok && strings.TrimSpace(s) != "" && (!emailOnly || looksLikeEmail(s)) {
				return strings.TrimSpace(s)
			}
		}
		if s, ok := t["id_token"].(string); ok {
			if e := jwtEmail(s); e != "" {
				return e
			}
		}
		for _, k := range slices.Sorted(mapKeys(t)) {
			if a := findAccount(t[k], emailOnly, depth+1); a != "" {
				return a
			}
		}
	case []any:
		for _, x := range t {
			if a := findAccount(x, emailOnly, depth+1); a != "" {
				return a
			}
		}
	}
	return ""
}

func looksLikeEmail(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && strings.IndexByte(s[at+1:], '.') > 0 && !strings.ContainsAny(s, " \t")
}

// stripLineComments drops whole-line // comments (copilot's config.json starts with
// them), leaving the JSON.
func stripLineComments(raw []byte) []byte {
	var out bytes.Buffer
	for line := range bytes.Lines(raw) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("//")) {
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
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

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
