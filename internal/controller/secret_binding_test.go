package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

// TestSwappedCredentialPayloadsDoNotLease: with two subscriptions' encrypted payloads
// swapped in the database (a write by something that holds syre.db but not the key),
// leasing either fails with a clear error, hands out neither bundle, and keeps no slot.
func TestSwappedCredentialPayloadsDoNotLease(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	h := th.h
	ctx := context.Background()
	now := time.Now().UTC()
	a := addSubscription(t, h, "cred_a", "claude", "Claude A", now)
	b := addSubscription(t, h, "cred_b", "claude", "Claude B", now.Add(time.Millisecond))

	// Before the swap each leases its own bundle.
	lease, err := h.subscriptions.AcquireLease(ctx, "claude", a.ID, "task-ok")
	if err != nil || lease.EnvVars["SYRE_TEST_ACCOUNT"] != "cred_a" {
		t.Fatalf("lease of A before the swap = %+v, %v", lease, err)
	}
	h.subscriptions.ReleaseLease(ctx, "task-ok")

	a, _ = th.st.GetSubscription(ctx, a.ID)
	b, _ = th.st.GetSubscription(ctx, b.ID)
	a.EncryptedPayload, b.EncryptedPayload = b.EncryptedPayload, a.EncryptedPayload
	for _, p := range []store.Subscription{a, b} {
		if err := th.st.UpdateSubscription(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	for _, p := range []store.Subscription{a, b} {
		for _, chat := range []bool{false, true} {
			var lease *protocol.CredentialLease
			var err error
			if chat {
				lease, err = h.subscriptions.ChatLease(ctx, "claude", p.ID)
			} else {
				lease, err = h.subscriptions.AcquireLease(ctx, "claude", p.ID, "task-"+p.ID)
			}
			if lease != nil || !errors.Is(err, secrets.ErrWrongRecord) {
				t.Fatalf("lease of %s (chat %v) after the swap = %+v, %v; want ErrWrongRecord", p.ID, chat, lease, err)
			}
			if !strings.Contains(err.Error(), "does not belong to this record") || strings.Contains(err.Error(), "SYRE_TEST_ACCOUNT") {
				t.Fatalf("error does not say the bundle belongs elsewhere, or leaks it: %v", err)
			}
		}
		if cur, _ := th.st.GetSubscription(ctx, p.ID); cur.ActiveSlots != 0 {
			t.Fatalf("%s keeps %d slots after failed leases", p.ID, cur.ActiveSlots)
		}
	}
	// Automatic selection does not fall back to the other account's bundle either.
	if lease, err := h.subscriptions.AcquireLease(ctx, "claude", "", "task-any"); lease != nil || !errors.Is(err, secrets.ErrWrongRecord) {
		t.Fatalf("automatic lease after the swap = %+v, %v; want ErrWrongRecord", lease, err)
	}
}

// TestSwappedSealedSettingsDoNotOpen: a sealed setting copied under another key (the LLM
// API key over an xAI management key and back) opens under neither key.
func TestSwappedSealedSettingsDoNotOpen(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, nil)
	ctx := context.Background()
	llmKey := "sk-llm-secret-value"
	if err := srv.applySettings(ctx, SettingsUpdate{LLMProvider: ptr("anthropic"), LLMAPIKey: &llmKey}); err != nil {
		t.Fatal(err)
	}
	xaiKey := "xai-mgmt-secret-value"
	// The xAI management key of Grok account "grok", sealed as the subscriptions seal it.
	xaiSetting := "xai_mgmt:grok"
	sealedXAI, err := srv.hub.secretBox.Seal(secrets.Setting(xaiSetting), `{"team_id":"team","key":"`+xaiKey+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.SetSettings(ctx, map[string]string{xaiSetting: sealedXAI}); err != nil {
		t.Fatal(err)
	}
	if !srv.hub.subscriptions.XAIBalance(ctx, "grok", "grok").Configured {
		t.Fatal("xAI key before the swap does not open")
	}

	all, _ := srv.store.GetAllSettings(ctx)
	swapped := map[string]string{llmAPIKeySetting: all[xaiSetting], xaiSetting: all[llmAPIKeySetting]}
	if err := srv.store.SetSettings(ctx, swapped); err != nil {
		t.Fatal(err)
	}

	if srv.hub.subscriptions.XAIBalance(ctx, "grok", "grok").Configured {
		t.Fatal("xAI key opened from the LLM key's ciphertext")
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var orch config.OrchestratorConfig
	saved, _ := srv.store.GetAllSettings(ctx)
	applySavedOrchestratorSettings(&orch, saved, srv.secrets, logger)
	if orch.APIKey != "" {
		t.Fatalf("LLM API key opened from the xAI key's ciphertext: %q", orch.APIKey)
	}
	if !strings.Contains(logs.String(), "does not belong to this record") {
		t.Fatalf("the refusal is not logged clearly: %s", logs.String())
	}
	if strings.Contains(logs.String(), xaiKey) || strings.Contains(logs.String(), llmKey) {
		t.Fatalf("log leaks a secret: %s", logs.String())
	}
}

// TestSwappedMCPSecretsDoNotOpen: agent profiles' MCP secrets swapped between profiles
// open for neither, and a PATCH of either fails instead of silently dropping them.
func TestSwappedMCPSecretsDoNotOpen(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, nil)
	ctx := context.Background()
	create := func(name, secret string) store.AgentProfileRecord {
		body := `{"name":"` + name + `","mcp_servers":{"gh":{"command":"gh-mcp"}},"mcp_secrets":{"gh:TOKEN":"` + secret + `"}}`
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/agent-profiles", strings.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", name, rec.Code, rec.Body.String())
		}
		p, err := srv.store.GetAgentProfile(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := srv.hub.subscriptions.OpenMCPSecrets(p.ID, p.MCPSecretsEncrypted); err != nil || got["gh:TOKEN"] != secret {
			t.Fatalf("secrets of %s = %v, %v", name, got, err)
		}
		return p
	}
	a, b := create("prof-a", "token-a"), create("prof-b", "token-b")
	a.MCPSecretsEncrypted, b.MCPSecretsEncrypted = b.MCPSecretsEncrypted, a.MCPSecretsEncrypted
	for _, p := range []store.AgentProfileRecord{a, b} {
		if err := srv.store.UpdateAgentProfile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []store.AgentProfileRecord{a, b} {
		if got, err := srv.hub.subscriptions.OpenMCPSecrets(p.ID, p.MCPSecretsEncrypted); got != nil || !errors.Is(err, secrets.ErrWrongRecord) {
			t.Fatalf("secrets of %s after the swap = %v, %v; want ErrWrongRecord", p.Name, got, err)
		}
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/agent-profiles/"+p.ID, strings.NewReader(`{"directives_md":"x"}`)))
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "token-") {
			t.Fatalf("PATCH of %s after the swap = %d %s; want a failure that leaks nothing", p.Name, rec.Code, rec.Body.String())
		}
		if cur, _ := srv.store.GetAgentProfile(ctx, p.ID); cur.MCPSecretsEncrypted != p.MCPSecretsEncrypted {
			t.Fatalf("failed PATCH of %s rewrote its secrets", p.Name)
		}
	}
}

// TestHarvestReplacingBundleSealsForThatProfile: a harvested login that replaces an
// existing profile's bundle (upsert by name) is sealed for that profile's id, so it
// leases; a new name gets a new profile whose bundle is sealed for the new id.
func TestHarvestReplacingBundleSealsForThatProfile(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	h := th.h
	ctx := context.Background()
	existing := addSubscription(t, h, "cred_x", "claude", "Claude X", time.Now().UTC())
	fresh := &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "new-login"}}
	saved, err := h.subscriptions.SaveHarvested(ctx, "Claude X", "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthAPIKey, Bundle: fresh}, 2, subscription.HarvestReplace)
	if err != nil || saved.ID != existing.ID {
		t.Fatalf("harvest over Claude X = %+v, %v; want profile %s updated", saved, err, existing.ID)
	}
	lease, err := h.subscriptions.AcquireLease(ctx, "claude", existing.ID, "t1")
	if err != nil || lease.EnvVars["ANTHROPIC_API_KEY"] != "new-login" {
		t.Fatalf("lease after harvest = %+v, %v", lease, err)
	}
	created, err := h.subscriptions.SaveHarvested(ctx, "Claude Y", "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthAPIKey, Bundle: fresh}, 2, subscription.HarvestReplace)
	if err != nil || created.ID == "" || created.ID == existing.ID {
		t.Fatalf("harvest of a new name = %+v, %v", created, err)
	}
	stored, _ := th.st.GetSubscription(ctx, created.ID)
	if b, err := h.subscriptions.OpenCredentialBundle(stored); err != nil || b.EnvVars["ANTHROPIC_API_KEY"] != "new-login" {
		t.Fatalf("new profile's bundle = %+v, %v", b, err)
	}
}

// TestCredentialPatchKeepsConcurrentRefresh: a PATCH applies its fields to the row as it
// is when written, so a bundle rotated after the PATCH handler started is not
// overwritten with the bundle it read (AUTH-11).
func TestCredentialPatchKeepsConcurrentRefresh(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	p := addSubscription(t, th.h, "cred_r", "claude", "Claude R", time.Now().UTC())
	stale := p
	rotated, err := th.h.subscriptions.SealCredentialBundle(p.ID, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_TEST_ACCOUNT": "rotated"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MutateSubscription(ctx, th.st, p.ID, func(cur *store.Subscription) (bool, error) {
		cur.EncryptedPayload = rotated
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	// A whole-row write from the stale read is refused rather than reverting the rotation.
	stale.Name = "Renamed"
	if err := th.st.UpdateSubscription(ctx, stale); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale write = %v, want ErrStale", err)
	}
	if _, err := store.MutateSubscription(ctx, th.st, p.ID, func(cur *store.Subscription) (bool, error) {
		cur.Name = "Renamed"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	cur, _ := th.st.GetSubscription(ctx, p.ID)
	b, err := th.h.subscriptions.OpenCredentialBundle(cur)
	if err != nil || cur.Name != "Renamed" || b.EnvVars["SYRE_TEST_ACCOUNT"] != "rotated" {
		t.Fatalf("after rename: name %q, bundle %+v, %v; want both changes", cur.Name, b, err)
	}
}
