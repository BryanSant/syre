// Package gcpauth trades a Google service account's JSON key for an OAuth 2.0 access
// token with the standard library only (the JWT bearer grant, RFC 7523: an RS256
// assertion signed with the account's private key). Syre calls Google with it twice:
// Artifact Registry's registry password (docs/design/registry.md, "External registries")
// and Cloud Storage as the hub's blob store (docs/design/blobs.md). It carries this
// instead of a Google SDK: no metadata server, no workload identity, no refresh token.
package gcpauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// Scopes Syre asks for.
const (
	// ScopeCloudPlatform is every Google Cloud API (Artifact Registry's token).
	ScopeCloudPlatform = "https://www.googleapis.com/auth/cloud-platform"
	// ScopeStorageReadWrite reads and writes Cloud Storage objects (the blob store).
	ScopeStorageReadWrite = "https://www.googleapis.com/auth/devstorage.read_write"
)

// DefaultTokenURI is where a key without token_uri gets its token.
const DefaultTokenURI = "https://oauth2.googleapis.com/token"

// ServiceAccount is the part of a service account JSON key the grant needs.
type ServiceAccount struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	TokenURI     string `json:"token_uri"`
}

// String names the account, never its key.
func (k ServiceAccount) String() string { return "service account " + k.ClientEmail }

// ParseServiceAccount reads a service account JSON key and checks its private key.
func ParseServiceAccount(raw []byte) (ServiceAccount, error) {
	var k ServiceAccount
	if err := json.Unmarshal(raw, &k); err != nil {
		return k, fmt.Errorf("the service account key is not JSON: %w", err)
	}
	if k.Type != "service_account" || k.ClientEmail == "" || k.PrivateKey == "" {
		return k, errors.New("the key is not a service account key (type service_account, client_email, private_key)")
	}
	if _, err := rsaKey(k.PrivateKey); err != nil {
		return k, err
	}
	if k.TokenURI == "" {
		k.TokenURI = DefaultTokenURI
	}
	return k, nil
}

func rsaKey(p string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(p))
	if block == nil {
		return nil, errors.New("the service account's private_key is not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("the service account's private key is not RSA")
	}
	k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the service account's private key: %w", err)
	}
	return k, nil
}

// Assertion is the grant's assertion for scope at now: RS256 over the account's claims,
// valid for an hour.
func (k ServiceAccount) Assertion(scope string, now time.Time) (string, error) {
	key, err := rsaKey(k.PrivateKey)
	if err != nil {
		return "", err
	}
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if k.PrivateKeyID != "" {
		header["kid"] = k.PrivateKeyID
	}
	claims := map[string]any{"iss": k.ClientEmail, "scope": scope, "aud": k.TokenURI, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	h, err := json.Marshal(header, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// Token is an access token and when it expires.
type Token struct {
	AccessToken string
	Expires     time.Time
}

// String never shows the token.
func (t Token) String() string { return "access token until " + t.Expires.UTC().Format(time.RFC3339) }

// Token trades the key for an access token for scope (about an hour). An error names the
// token endpoint and its status, never the assertion.
func (k ServiceAccount) Token(ctx context.Context, hc *http.Client, scope string, now time.Time) (Token, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	now = now.UTC()
	assertion, err := k.Assertion(scope, now)
	if err != nil {
		return Token{}, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.TokenURI, strings.NewReader(form))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("the Google token endpoint: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, fmt.Errorf("the Google token endpoint: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		msg = textutil.TruncateBytes(msg, 300)

		return Token{}, fmt.Errorf("the Google token endpoint answered %d: %s", resp.StatusCode, msg)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Token{}, fmt.Errorf("the Google token endpoint: the answer does not read: %w", err)
	}
	if out.AccessToken == "" {
		return Token{}, errors.New("the Google token endpoint: an answer without an access token")
	}
	life := time.Duration(out.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Hour
	}
	return Token{AccessToken: out.AccessToken, Expires: now.Add(life)}, nil
}
