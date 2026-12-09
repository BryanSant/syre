package providers

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// oauthTokens is a token endpoint's answer to a refresh_token grant.
type oauthTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

// expiresAt is when the new access token expires (nil when the endpoint did not say).
func (t oauthTokens) expiresAt() *time.Time {
	if t.ExpiresIn <= 0 {
		return nil
	}
	at := time.Now().UTC().Add(time.Duration(t.ExpiresIn) * time.Second)
	return &at
}

// refreshJSON exchanges refreshToken at tokenURL with a JSON body (client_id when set).
func refreshJSON(ctx context.Context, client *http.Client, provider, tokenURL, refreshToken, clientID string) (oauthTokens, error) {
	payload := map[string]string{"grant_type": "refresh_token", "refresh_token": refreshToken}
	if clientID != "" {
		payload["client_id"] = clientID
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return oauthTokens{}, err
	}
	return refreshExchange(ctx, client, provider, tokenURL, "application/json", bytes.NewReader(body))
}

// refreshForm exchanges a refresh_token grant at tokenURL with a form body.
func refreshForm(ctx context.Context, client *http.Client, provider, tokenURL string, form url.Values) (oauthTokens, error) {
	form.Set("grant_type", "refresh_token")
	return refreshExchange(ctx, client, provider, tokenURL, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
}

// refreshExchange posts a refresh request and reads the new tokens. A 400/401/403 is a
// RefreshRejectedError (the login is gone), any other failure status a
// RefreshFailedError.
func refreshExchange(ctx context.Context, client *http.Client, provider, tokenURL, contentType string, body io.Reader) (oauthTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, body)
	if err != nil {
		return oauthTokens{}, err
	}
	req.Header.Set("Content-Type", contentType)
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return oauthTokens{}, fmt.Errorf("%s oauth refresh request: %w", provider, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) //nolint:errcheck // a short read fails the decode below
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oauthTokens{}, refreshStatusError(provider, resp.StatusCode, respBody)
	}
	var t oauthTokens
	if err := json.Unmarshal(respBody, &t); err != nil || t.AccessToken == "" {
		return oauthTokens{}, fmt.Errorf("%s oauth refresh: invalid response", provider)
	}
	return t, nil
}
