package auth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

type stubRefreshProvider struct {
	id       string
	newToken string
	err      error
	calls    int
}

func (s *stubRefreshProvider) ProviderID() string { return s.id }
func (s *stubRefreshProvider) Harvest(string) (*protocol.CredentialBundle, *time.Time, error) {
	return nil, nil, providers.ErrUnsupported
}
func (s *stubRefreshProvider) PrepareSlot(string, *protocol.CredentialBundle, providers.SlotOptions) ([]string, func(), error) {
	return nil, func() {}, nil
}
func (s *stubRefreshProvider) StripForLease(b *protocol.CredentialBundle) *protocol.CredentialBundle {
	return b
}
func (s *stubRefreshProvider) Refresh(_ context.Context, b *protocol.CredentialBundle) (*protocol.CredentialBundle, *time.Time, error) {
	s.calls++
	if s.err != nil {
		return nil, nil, s.err
	}
	exp := time.Now().UTC().Add(2 * time.Hour)
	return &protocol.CredentialBundle{
		EnvVars: map[string]string{"TOKEN": s.newToken},
	}, &exp, nil
}

func TestRefresherRotatesExpiringAndRecoversCooldown(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(&protocol.CredentialBundle{EnvVars: map[string]string{"TOKEN": "old"}})
	sealed, _ := box.Seal(string(raw))

	soon := time.Now().UTC().Add(5 * time.Minute)
	p1, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		Name:             "claude-1",
		Provider:         "claude",
		AuthType:         store.CredAuthOAuthBundle,
		EncryptedPayload: sealed,
		ExpiresAt:        &soon,
		RefreshSupported: true,
		Status:           store.CredStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}

	pastCool := time.Now().UTC().Add(-2 * time.Minute)
	p2, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		Name:             "claude-2",
		Provider:         "claude",
		AuthType:         store.CredAuthOAuthBundle,
		EncryptedPayload: sealed,
		Status:           store.CredStatusCoolingDown,
		CooldownUntil:    &pastCool,
		CooldownReason:   "429",
	})
	if err != nil {
		t.Fatal(err)
	}

	stub := &stubRefreshProvider{id: "claude", newToken: "fresh-token"}
	updatedCalls := 0
	ref := NewRefresher(RefresherOptions{
		Store:            st,
		Box:              box,
		ProviderOverride: map[string]providers.CredentialProvider{"claude": stub},
		OnUpdated:        func(context.Context) { updatedCalls++ },
	})
	ref.Tick(ctx)

	if stub.calls != 1 {
		t.Fatalf("stub.calls = %d, want 1", stub.calls)
	}
	if updatedCalls != 1 {
		t.Fatalf("updatedCalls = %d, want 1", updatedCalls)
	}
	got1, _ := st.GetCredentialProfile(ctx, p1.ID)
	pt, _ := box.Open(got1.EncryptedPayload)
	var b protocol.CredentialBundle
	_ = json.Unmarshal([]byte(pt), &b)
	if b.EnvVars["TOKEN"] != "fresh-token" {
		t.Fatalf("refreshed TOKEN = %q, want fresh-token", b.EnvVars["TOKEN"])
	}
	got2, _ := st.GetCredentialProfile(ctx, p2.ID)
	if got2.Status != store.CredStatusActive {
		t.Fatalf("p2 status = %q, want active after cooldown recovery", got2.Status)
	}

	// Simulate 401 revoked refresh -> transitions to expired.
	stub.err = errors.New("claude oauth refresh failed (401): invalid_grant")
	got1.ExpiresAt = &soon
	_ = st.UpdateCredentialProfile(ctx, got1)
	ref.Tick(ctx)
	got1After, _ := st.GetCredentialProfile(ctx, p1.ID)
	if got1After.Status != store.CredStatusExpired {
		t.Fatalf("p1 status after 401 = %q, want expired", got1After.Status)
	}
}
