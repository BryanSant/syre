package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
)

func TestSubscriptionsAPIMetadataOnlyAndEncryption(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	// Create an API-key subscription.
	secretKey := "sk-ant-super-secret-value-12345"
	body, _ := json.Marshal(map[string]any{
		"name":                 "claude-work",
		"provider":             "claude",
		"secret":               secretKey,
		"max_concurrent_slots": 3,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/subscriptions", bytes.NewReader(body))
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/subscriptions status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("POST response leaked raw secret key")
	}

	var meta protocol.SubscriptionMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if meta.AuthType != protocol.SubscriptionAuthAPIKey || meta.Billing != protocol.SubscriptionBillingMetered || meta.ExpiresAt != nil || meta.ExpiresSoon {
		t.Fatalf("an API key is metered and has no end: %+v", meta)
	}
	if meta.Name != "claude-work" || meta.Provider != "claude" || meta.MaxConcurrentSlots != 3 || meta.Status != protocol.SubscriptionStatusActive {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Stored payload must be sealed with secrets.Box and not contain plaintext.
	stored, err := srv.store.GetSubscription(ctx, meta.ID)
	if err != nil {
		t.Fatalf("GetSubscription: %v", err)
	}
	if !secrets.IsSealed(stored.EncryptedPayload) || strings.Contains(stored.EncryptedPayload, secretKey) {
		t.Fatalf("stored payload is not properly sealed")
	}

	// OpenCredentialBundle decrypts the exact key.
	bundle, err := srv.hub.subscriptions.OpenCredentialBundle(stored)
	if err != nil {
		t.Fatalf("OpenCredentialBundle: %v", err)
	}
	if bundle.EnvVars["ANTHROPIC_API_KEY"] != secretKey {
		t.Fatalf("decrypted ANTHROPIC_API_KEY = %q, want %q", bundle.EnvVars["ANTHROPIC_API_KEY"], secretKey)
	}

	// GET /api/subscriptions lists metadata without leaking secrets.
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/subscriptions status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretKey) || strings.Contains(rec.Body.String(), "enc:v") {
		t.Fatalf("GET /api/subscriptions leaked secret or ciphertext")
	}

	// PATCH disables the subscription.
	patchBody := `{"status":"disabled","max_concurrent_slots":5}`
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/subscriptions/"+meta.ID, strings.NewReader(patchBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/subscriptions status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated protocol.SubscriptionMeta
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Status != protocol.SubscriptionStatusDisabled || updated.MaxConcurrentSlots != 5 {
		t.Fatalf("unexpected updated meta: %+v", updated)
	}

	// DELETE removes the subscription.
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/subscriptions/"+meta.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/subscriptions status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions/"+meta.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted subscription status = %d, want 404", rec.Code)
	}
}

// A pasted secret is what the hub says it is: a `claude setup-token` token is a
// long-lived token on the plan, in the variable the CLI reads it from, ending a year on
// unless told when; near its end the subscription says so; and replacing it with an API
// key makes the subscription an API key's.
func TestSubscriptionSecretIsClassifiedByTheHub(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) { c.NoAuth = true })
	ctx := context.Background()
	call := func(method, path string, body map[string]any) (int, protocol.SubscriptionMeta, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(raw)))
		var meta protocol.SubscriptionMeta
		_ = json.Unmarshal(rec.Body.Bytes(), &meta)
		return rec.Code, meta, rec.Body.String()
	}
	const token = "sk-ant-oat01-0123456789abcdefghij"

	code, meta, raw := call(http.MethodPost, "/api/subscriptions", map[string]any{"name": "second", "provider": "claude", "secret": " " + token + "\n"})
	if code != http.StatusCreated || strings.Contains(raw, token) {
		t.Fatalf("create: status %d, body %s", code, raw)
	}
	if meta.AuthType != protocol.SubscriptionAuthLongLivedToken || meta.Billing != protocol.SubscriptionBillingPlan || meta.RefreshSupported {
		t.Fatalf("a setup token is a long-lived token on the plan that nothing refreshes: %+v", meta)
	}
	if meta.ExpiresAt == nil || meta.ExpiresSoon {
		t.Fatalf("a new setup token ends in a year, not soon: %+v", meta)
	}
	if d := time.Until(*meta.ExpiresAt); d < 364*24*time.Hour || d > 366*24*time.Hour {
		t.Fatalf("expires in %s, want a year", d)
	}
	stored, err := srv.store.GetSubscription(ctx, meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := srv.hub.subscriptions.OpenCredentialBundle(stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.EnvVars) != 1 || bundle.EnvVars["CLAUDE_CODE_OAUTH_TOKEN"] != token {
		t.Fatalf("the token is not in CLAUDE_CODE_OAUTH_TOKEN alone (%d variables)", len(bundle.EnvVars))
	}

	// Told when it ends, and that is within the warning time.
	soon := time.Now().Add(10 * 24 * time.Hour).UTC()
	code, meta2, raw := call(http.MethodPost, "/api/subscriptions", map[string]any{"name": "old token", "provider": "claude", "secret": token, "expires_at": soon})
	if code != http.StatusCreated || !meta2.ExpiresSoon || meta2.ExpiresAt == nil || !meta2.ExpiresAt.Equal(soon.Truncate(time.Millisecond)) && meta2.ExpiresAt.Sub(soon).Abs() > time.Second {
		t.Fatalf("a token ending in ten days: status %d, %+v, body %s", code, meta2, raw)
	}

	// Replaced by an API key: the subscription is an API key's, with no end.
	code, meta3, raw := call(http.MethodPatch, "/api/subscriptions/"+meta.ID, map[string]any{"secret": "sk-ant-api03-0123456789abcdefghij"})
	if code != http.StatusOK || meta3.AuthType != protocol.SubscriptionAuthAPIKey || meta3.Billing != protocol.SubscriptionBillingMetered || meta3.ExpiresAt != nil {
		t.Fatalf("replace with an API key: status %d, %+v, body %s", code, meta3, raw)
	}

	for name, body := range map[string]map[string]any{
		"too short":         {"name": "x", "provider": "claude", "secret": "short"},
		"nothing to keep":   {"name": "x", "provider": "claude"},
		"secret and bundle": {"name": "x", "provider": "claude", "secret": token, "bundle": map[string]any{"env_vars": map[string]string{"A": "b"}}},
		"old field":         {"name": "x", "provider": "claude", "api_key": token},
	} {
		if code, _, raw := call(http.MethodPost, "/api/subscriptions", body); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, body %s", name, code, raw)
		}
	}
}
