package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

func TestCredentialVaultAPIMetadataOnlyAndEncryption(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	// Create an API-key profile.
	secretKey := "sk-ant-super-secret-value-12345"
	body, _ := json.Marshal(map[string]any{
		"name":                 "claude-work",
		"provider":             "claude",
		"auth_type":            "api_key",
		"api_key":              secretKey,
		"max_concurrent_slots": 3,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/credentials", bytes.NewReader(body))
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/credentials status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("POST response leaked raw secret key")
	}

	var meta protocol.CredentialProfileMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if meta.Name != "claude-work" || meta.Provider != "claude" || meta.MaxConcurrentSlots != 3 || meta.Status != store.CredStatusActive {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// Stored payload must be sealed with secrets.Box and not contain plaintext.
	stored, err := srv.store.GetCredentialProfile(ctx, meta.ID)
	if err != nil {
		t.Fatalf("GetCredentialProfile: %v", err)
	}
	if !secrets.IsSealed(stored.EncryptedPayload) || strings.Contains(stored.EncryptedPayload, secretKey) {
		t.Fatalf("stored payload is not properly sealed")
	}

	// OpenCredentialBundle decrypts the exact key.
	bundle, err := srv.hub.OpenCredentialBundle(stored)
	if err != nil {
		t.Fatalf("OpenCredentialBundle: %v", err)
	}
	if bundle.EnvVars["ANTHROPIC_API_KEY"] != secretKey {
		t.Fatalf("decrypted ANTHROPIC_API_KEY = %q, want %q", bundle.EnvVars["ANTHROPIC_API_KEY"], secretKey)
	}

	// GET /api/credentials lists metadata without leaking secrets.
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/credentials status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretKey) || strings.Contains(rec.Body.String(), "enc:v") {
		t.Fatalf("GET /api/credentials leaked secret or ciphertext")
	}

	// PATCH disables the profile.
	patchBody := `{"status":"disabled","max_concurrent_slots":5}`
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/credentials/"+meta.ID, strings.NewReader(patchBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/credentials status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var updated protocol.CredentialProfileMeta
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Status != store.CredStatusDisabled || updated.MaxConcurrentSlots != 5 {
		t.Fatalf("unexpected updated meta: %+v", updated)
	}

	// DELETE removes the profile.
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/credentials/"+meta.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/credentials status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/credentials/"+meta.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted profile status = %d, want 404", rec.Code)
	}
}
