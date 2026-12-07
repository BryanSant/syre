package registry

import (
	"bytes"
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

	"github.com/BryanSant/syre/internal/oci"
	"github.com/BryanSant/syre/internal/sigv4"
)

// Minting the cloud registries' passwords, with the standard library only (no AWS or
// Google SDK): ECR's GetAuthorizationToken signed with Signature Version 4, and Google's
// OAuth 2.0 JWT bearer grant signed with a service account's RSA key.

// awsKey is an AWS access key.
type awsKey = sigv4.Credentials

// ecrTarget is GetAuthorizationToken's X-Amz-Target.
const ecrTarget = "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken"

// ecrToken asks ECR in region for a registry password (user AWS; 12 hours).
func (e *Externals) ecrToken(ctx context.Context, region string, key awsKey) (minted, error) {
	if key.AccessKeyID == "" || key.SecretAccessKey == "" {
		return minted{}, errors.New("ECR needs an AWS access key (stored, or AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in the hub's environment)")
	}
	body := []byte("{}")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.ecrURL(region), bytes.NewReader(body))
	if err != nil {
		return minted{}, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", ecrTarget)
	if err := sigv4.Sign(req, body, key, region, "ecr", e.now()); err != nil {
		return minted{}, err
	}
	raw, err := e.call(req, "ECR GetAuthorizationToken")
	if err != nil {
		return minted{}, err
	}
	var out struct {
		AuthorizationData []struct {
			AuthorizationToken string  `json:"authorizationToken"`
			ExpiresAt          float64 `json:"expiresAt"`
		} `json:"authorizationData"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return minted{}, fmt.Errorf("ECR GetAuthorizationToken: the answer does not read: %w", err)
	}
	if len(out.AuthorizationData) == 0 {
		return minted{}, errors.New("ECR GetAuthorizationToken: an answer without a token")
	}
	ad := out.AuthorizationData[0]
	dec, err := base64.StdEncoding.DecodeString(ad.AuthorizationToken)
	user, pass, ok := strings.Cut(string(dec), ":")
	if err != nil || !ok || pass == "" {
		return minted{}, errors.New("ECR GetAuthorizationToken: the token is not base64 user:password")
	}
	expires := time.Unix(int64(ad.ExpiresAt), 0)
	if ad.ExpiresAt == 0 {
		expires = e.now().Add(12 * time.Hour)
	}
	return minted{cred: oci.Credential{Username: user, Password: pass}, expires: expires}, nil
}

// serviceAccount is the part of a Google service account JSON key the grant needs.
type serviceAccount struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	TokenURI     string `json:"token_uri"`
}

// defaultGoogleTokenURI is where a key without token_uri gets its token.
const defaultGoogleTokenURI = "https://oauth2.googleapis.com/token"

// garScope is the OAuth scope Artifact Registry's token is asked with.
const garScope = "https://www.googleapis.com/auth/cloud-platform"

func parseServiceAccount(raw []byte) (serviceAccount, error) {
	var k serviceAccount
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
		k.TokenURI = defaultGoogleTokenURI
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

// garToken trades a service account key for an access token (the JWT bearer grant,
// RFC 7523): a registry password for user oauth2accesstoken, for about an hour.
func (e *Externals) garToken(ctx context.Context, raw []byte) (minted, error) {
	k, err := parseServiceAccount(raw)
	if err != nil {
		return minted{}, err
	}
	now := e.now().UTC()
	assertion, err := signJWT(k, now)
	if err != nil {
		return minted{}, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.TokenURI, strings.NewReader(form))
	if err != nil {
		return minted{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := e.call(req, "the Google token endpoint")
	if err != nil {
		return minted{}, err
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return minted{}, fmt.Errorf("the Google token endpoint: the answer does not read: %w", err)
	}
	if out.AccessToken == "" {
		return minted{}, errors.New("the Google token endpoint: an answer without an access token")
	}
	life := time.Duration(out.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Hour
	}
	return minted{cred: oci.Credential{Username: "oauth2accesstoken", Password: out.AccessToken}, expires: now.Add(life)}, nil
}

// signJWT is the grant's assertion: RS256 over the service account's claims.
func signJWT(k serviceAccount, now time.Time) (string, error) {
	key, err := rsaKey(k.PrivateKey)
	if err != nil {
		return "", err
	}
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if k.PrivateKeyID != "" {
		header["kid"] = k.PrivateKeyID
	}
	claims := map[string]any{"iss": k.ClientEmail, "scope": garScope, "aud": k.TokenURI, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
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

// call sends a minting request and reads its answer (an error names the API and its
// status, never the request's secrets).
func (e *Externals) call(req *http.Request, what string) ([]byte, error) {
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("%s answered %d: %s", what, resp.StatusCode, msg)
	}
	return body, nil
}
