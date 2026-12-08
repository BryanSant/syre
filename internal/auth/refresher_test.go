package auth

import (
	"context"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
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
	// during runs inside Refresh, as another writer changing the row mid-refresh.
	during func()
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
	if s.during != nil {
		s.during()
	}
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
	soon := time.Now().UTC().Add(5 * time.Minute)
	p1, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:               "cred_1",
		Name:             "claude-1",
		Provider:         "claude",
		AuthType:         store.CredAuthOAuthBundle,
		EncryptedPayload: sealBundle(t, box, "cred_1", "old"),
		ExpiresAt:        &soon,
		RefreshSupported: true,
		Status:           store.CredStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}

	pastCool := time.Now().UTC().Add(-2 * time.Minute)
	p2, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:               "cred_2",
		Name:             "claude-2",
		Provider:         "claude",
		AuthType:         store.CredAuthOAuthBundle,
		EncryptedPayload: sealBundle(t, box, "cred_2", "old"),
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
	if tok := openToken(t, box, got1); tok != "fresh-token" {
		t.Fatalf("refreshed TOKEN = %q, want fresh-token", tok)
	}
	got2, _ := st.GetCredentialProfile(ctx, p2.ID)
	if got2.Status != store.CredStatusActive {
		t.Fatalf("p2 status = %q, want active after cooldown recovery", got2.Status)
	}

	// Simulate 401 revoked refresh -> transitions to expired.
	stub.err = &providers.RefreshRejectedError{Provider: "claude", Status: 401, Code: "invalid_grant"}
	got1.ExpiresAt = &soon
	if err := st.UpdateCredentialProfile(ctx, got1); err != nil {
		t.Fatal(err)
	}
	ref.Tick(ctx)
	got1After, _ := st.GetCredentialProfile(ctx, p1.ID)
	if got1After.Status != store.CredStatusExpired {
		t.Fatalf("p1 status after 401 = %q, want expired", got1After.Status)
	}
}

func sealBundle(t *testing.T, box *secrets.Box, id, token string) string {
	t.Helper()
	raw, _ := json.Marshal(&protocol.CredentialBundle{EnvVars: map[string]string{"TOKEN": token}})
	sealed, err := box.Seal(secrets.CredentialProfile(id), string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func openToken(t *testing.T, box *secrets.Box, p store.CredentialProfile) string {
	t.Helper()
	pt, err := box.Open(secrets.CredentialProfile(p.ID), p.EncryptedPayload)
	if err != nil {
		t.Fatal(err)
	}
	var b protocol.CredentialBundle
	if err := json.Unmarshal([]byte(pt), &b); err != nil {
		t.Fatal(err)
	}
	return b.EnvVars["TOKEN"]
}

func refresherFixture(t *testing.T) (*sqlite.SQLiteStore, *secrets.Box, store.CredentialProfile) {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().UTC().Add(5 * time.Minute)
	p, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID: "cred_a", Name: "claude-a", Provider: "claude", AuthType: store.CredAuthOAuthBundle,
		EncryptedPayload: sealBundle(t, box, "cred_a", "old"), ExpiresAt: &soon,
		RefreshSupported: true, Status: store.CredStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, box, p
}

// TestRefresherKeepsConcurrentChanges: a rename and a cooldown made while the refresh
// call is in flight survive the refresher's write of the rotated bundle (AUTH-11).
func TestRefresherKeepsConcurrentChanges(t *testing.T) {
	ctx := context.Background()
	st, box, p := refresherFixture(t)
	stub := &stubRefreshProvider{id: "claude", newToken: "rotated"}
	stub.during = func() {
		cur, _ := st.GetCredentialProfile(ctx, p.ID)
		cur.Name = "renamed"
		cur.CooldownReason = "set meanwhile"
		if err := st.UpdateCredentialProfile(ctx, cur); err != nil {
			t.Error(err)
		}
	}
	ref := NewRefresher(RefresherOptions{Store: st, Box: box, ProviderOverride: map[string]providers.CredentialProvider{"claude": stub}})
	if updated, err := ref.RefreshProfile(ctx, p.ID); err != nil || !updated {
		t.Fatalf("RefreshProfile = %v, %v", updated, err)
	}
	got, _ := st.GetCredentialProfile(ctx, p.ID)
	if got.Name != "renamed" || got.CooldownReason != "set meanwhile" {
		t.Fatalf("concurrent change lost: name %q, reason %q", got.Name, got.CooldownReason)
	}
	if tok := openToken(t, box, got); tok != "rotated" {
		t.Fatalf("token = %q, want the rotated one", tok)
	}
}

// TestRefresherDropsResultWhenBundleReplaced: a new login stored while the refresh is in
// flight wins over the refreshed old bundle, and a failed refresh of the old bundle does
// not mark the new one expired.
func TestRefresherDropsResultWhenBundleReplaced(t *testing.T) {
	ctx := context.Background()
	for _, fail := range []bool{false, true} {
		st, box, p := refresherFixture(t)
		stub := &stubRefreshProvider{id: "claude", newToken: "rotated-old"}
		if fail {
			stub.err = &providers.RefreshRejectedError{Provider: "claude", Status: 401, Code: "invalid_grant"}
		}
		stub.during = func() {
			cur, _ := st.GetCredentialProfile(ctx, p.ID)
			cur.EncryptedPayload = sealBundle(t, box, p.ID, "new-login")
			if err := st.UpdateCredentialProfile(ctx, cur); err != nil {
				t.Error(err)
			}
		}
		ref := NewRefresher(RefresherOptions{Store: st, Box: box, ProviderOverride: map[string]providers.CredentialProvider{"claude": stub}})
		_, _ = ref.RefreshProfile(ctx, p.ID)
		got, _ := st.GetCredentialProfile(ctx, p.ID)
		if tok := openToken(t, box, got); tok != "new-login" || got.Status != store.CredStatusActive {
			t.Fatalf("fail=%v: token %q, status %q; want the new login, active", fail, tok, got.Status)
		}
	}
}

// TestRefresherRefusesMovedPayload: a bundle copied from another profile's row does not
// open, so the refresher neither refreshes nor rewrites it.
func TestRefresherRefusesMovedPayload(t *testing.T) {
	ctx := context.Background()
	st, box, p := refresherFixture(t)
	cur, _ := st.GetCredentialProfile(ctx, p.ID)
	cur.EncryptedPayload = sealBundle(t, box, "cred_other", "other-account")
	if err := st.UpdateCredentialProfile(ctx, cur); err != nil {
		t.Fatal(err)
	}
	stub := &stubRefreshProvider{id: "claude", newToken: "x"}
	ref := NewRefresher(RefresherOptions{Store: st, Box: box, ProviderOverride: map[string]providers.CredentialProvider{"claude": stub}})
	_, err := ref.RefreshProfile(ctx, p.ID)
	if !errors.Is(err, secrets.ErrWrongRecord) || stub.calls != 0 {
		t.Fatalf("RefreshProfile of a moved payload = %v after %d provider calls; want ErrWrongRecord, none", err, stub.calls)
	}
	if strings.Contains(err.Error(), "other-account") {
		t.Fatalf("error leaks the other bundle: %v", err)
	}
}

func TestRefresherCallbacksRefreshedExpiredAndExpiring(t *testing.T) {
	ctx := context.Background()
	st, box, p := refresherFixture(t)

	// Add a non-refreshable profile expiring in 2 hours.
	expSoon := time.Now().UTC().Add(2 * time.Hour)
	_, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:               "cred_nonref",
		Name:             "copilot-personal",
		Provider:         "copilot",
		AuthType:         store.CredAuthOAuthBundle,
		EncryptedPayload: sealBundle(t, box, "cred_nonref", "ghu_1"),
		ExpiresAt:        &expSoon,
		RefreshSupported: false,
		Status:           store.CredStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}

	var refreshedIDs, expiringIDs, expiredIDs []string
	stub := &stubRefreshProvider{id: "claude", newToken: "fresh"}
	ref := NewRefresher(RefresherOptions{
		Store:              st,
		Box:                box,
		ProviderOverride:   map[string]providers.CredentialProvider{"claude": stub},
		OnProfileRefreshed: func(_ context.Context, id string) { refreshedIDs = append(refreshedIDs, id) },
		OnProfileExpiring:  func(_ context.Context, id, _, _ string, _ time.Time) { expiringIDs = append(expiringIDs, id) },
		OnProfileExpired:   func(_ context.Context, id, _, _, _ string) { expiredIDs = append(expiredIDs, id) },
	})
	ref.Tick(ctx)

	if len(refreshedIDs) != 1 || refreshedIDs[0] != p.ID {
		t.Fatalf("refreshedIDs = %v, want [%s]", refreshedIDs, p.ID)
	}
	if len(expiringIDs) != 1 || expiringIDs[0] != "cred_nonref" {
		t.Fatalf("expiringIDs = %v, want [cred_nonref]", expiringIDs)
	}

	// Now force an auth failure to verify OnProfileExpired fires.
	stub.err = &providers.RefreshRejectedError{Provider: "claude", Status: 401, Code: "invalid_grant"}
	_, _ = ref.RefreshProfile(ctx, p.ID)
	if len(expiredIDs) != 1 || expiredIDs[0] != p.ID {
		t.Fatalf("expiredIDs = %v, want [%s]", expiredIDs, p.ID)
	}
}

// TestRefresherBacksOffTransientFailures: a refresh that fails for a transient reason
// (not a rejected token) leaves the profile active and waits a doubling interval before
// the next try, instead of calling the vendor on every tick.
func TestRefresherBacksOffTransientFailures(t *testing.T) {
	ctx := context.Background()
	st, box, p := refresherFixture(t)
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	stub := &stubRefreshProvider{id: "claude", newToken: "fresh", err: &providers.RefreshFailedError{Provider: "claude", Status: 503}}
	ref := NewRefresher(RefresherOptions{
		Store: st, Box: box, Now: clock, Interval: time.Minute,
		ProviderOverride: map[string]providers.CredentialProvider{"claude": stub},
	})
	ref.Tick(ctx)
	if stub.calls != 1 {
		t.Fatalf("calls after first tick = %d, want 1", stub.calls)
	}
	if got, _ := st.GetCredentialProfile(ctx, p.ID); got.Status != store.CredStatusActive {
		t.Fatalf("status after a 503 = %q, want active", got.Status)
	}
	ref.Tick(ctx) // inside the 1 min wait
	if stub.calls != 1 {
		t.Fatalf("calls inside the backoff = %d, want 1", stub.calls)
	}
	now = now.Add(61 * time.Second)
	ref.Tick(ctx) // second try; the next wait is 2 min
	now = now.Add(90 * time.Second)
	ref.Tick(ctx)
	if stub.calls != 2 {
		t.Fatalf("calls after 2.5 min = %d, want 2 (the second wait doubles)", stub.calls)
	}
	stub.err = nil
	now = now.Add(31 * time.Second)
	ref.Tick(ctx)
	if stub.calls != 3 {
		t.Fatalf("calls after the second wait = %d, want 3", stub.calls)
	}
	if got, _ := st.GetCredentialProfile(ctx, p.ID); openToken(t, box, got) != "fresh" {
		t.Fatal("the retry after the backoff did not store the refreshed bundle")
	}
	if ref.backingOff(p.ID, now) {
		t.Fatal("a successful refresh must clear the backoff")
	}
}
