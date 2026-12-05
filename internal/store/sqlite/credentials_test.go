package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func TestCredentialProfilesCRUDAndSlots(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	exp := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	if _, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{Name: "no-id", Provider: "claude", AuthType: store.CredAuthAPIKey, EncryptedPayload: "enc:v2:x"}); err == nil {
		t.Fatal("a credential profile without an id was stored")
	}
	created, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:                 store.NewCredentialProfileID(),
		Name:               "claude-personal",
		Provider:           "claude",
		AuthType:           store.CredAuthOAuthBundle,
		EncryptedPayload:   "enc:v2:opaque-ciphertext",
		ExpiresAt:          &exp,
		RefreshSupported:   true,
		MaxConcurrentSlots: 2,
	})
	if err != nil {
		t.Fatalf("CreateCredentialProfile: %v", err)
	}
	if created.Status != store.CredStatusActive {
		t.Fatalf("status = %q, want active", created.Status)
	}

	// Duplicate name fails with ErrConflict.
	_, err = st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:               store.NewCredentialProfileID(),
		Name:             "claude-personal",
		Provider:         "claude",
		AuthType:         store.CredAuthAPIKey,
		EncryptedPayload: "enc:v2:other",
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate name err = %v, want ErrConflict", err)
	}

	// Lookup by ID and by Name.
	gotByID, err := st.GetCredentialProfile(ctx, created.ID)
	if err != nil || gotByID.Name != "claude-personal" || !gotByID.RefreshSupported {
		t.Fatalf("GetCredentialProfile(id) = %+v, err=%v", gotByID, err)
	}
	gotByName, err := st.GetCredentialProfile(ctx, "claude-personal")
	if err != nil || gotByName.ID != created.ID {
		t.Fatalf("GetCredentialProfile(name) = %+v, err=%v", gotByName, err)
	}

	// Atomic slot acquire up to max_concurrent_slots=2.
	for i := 0; i < 2; i++ {
		ok, err := st.AcquireCredentialSlot(ctx, created.ID)
		if err != nil || !ok {
			t.Fatalf("AcquireCredentialSlot #%d = (%v, %v), want (true, nil)", i+1, ok, err)
		}
	}
	ok, err := st.AcquireCredentialSlot(ctx, created.ID)
	if err != nil || ok {
		t.Fatalf("AcquireCredentialSlot #3 = (%v, %v), want (false, nil)", ok, err)
	}

	// Release one slot and re-acquire.
	if err := st.ReleaseCredentialSlot(ctx, created.ID); err != nil {
		t.Fatalf("ReleaseCredentialSlot: %v", err)
	}
	ok, err = st.AcquireCredentialSlot(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("AcquireCredentialSlot after release = (%v, %v), want (true, nil)", ok, err)
	}

	// ResetAllCredentialActiveSlots zeroes active_slots.
	if err := st.ResetAllCredentialActiveSlots(ctx); err != nil {
		t.Fatalf("ResetAllCredentialActiveSlots: %v", err)
	}
	afterReset, _ := st.GetCredentialProfile(ctx, created.ID)
	if afterReset.ActiveSlots != 0 {
		t.Fatalf("ActiveSlots after reset = %d, want 0", afterReset.ActiveSlots)
	}

	// Cooldown transition + automatic recovery.
	coolUntil := time.Now().UTC().Add(-1 * time.Minute)
	afterReset.Status = store.CredStatusCoolingDown
	afterReset.CooldownUntil = &coolUntil
	afterReset.CooldownReason = "5-hour usage limit reached"
	if err := st.UpdateCredentialProfile(ctx, afterReset); err != nil {
		t.Fatalf("UpdateCredentialProfile: %v", err)
	}
	// A cooling-down subscription still has run slots (the hub decides when to use one);
	// an expired one has none.
	ok, err = st.AcquireCredentialSlot(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("AcquireCredentialSlot while cooling_down = (%v, %v), want (true, nil)", ok, err)
	}
	if err := st.ReleaseCredentialSlot(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	// A write based on an older read of the row is refused, not applied over the newer one.
	if err := st.UpdateCredentialProfile(ctx, afterReset); !errors.Is(err, store.ErrStale) {
		t.Fatalf("UpdateCredentialProfile from a stale read = %v, want ErrStale", err)
	}
	cooling, _ := st.GetCredentialProfile(ctx, created.ID)
	expired := cooling
	expired.Status = store.CredStatusExpired
	if err := st.UpdateCredentialProfile(ctx, expired); err != nil {
		t.Fatalf("UpdateCredentialProfile: %v", err)
	}
	if ok, err = st.AcquireCredentialSlot(ctx, created.ID); err != nil || ok {
		t.Fatalf("AcquireCredentialSlot while expired = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.MutateCredentialProfile(ctx, st, created.ID, func(p *store.CredentialProfile) (bool, error) {
		p.Status, p.CooldownUntil, p.CooldownReason = cooling.Status, cooling.CooldownUntil, cooling.CooldownReason
		return true, nil
	}); err != nil {
		t.Fatalf("MutateCredentialProfile: %v", err)
	}
	recovered, err := st.RecoverExpiredCredentialCooldowns(ctx, time.Now().UTC())
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverExpiredCredentialCooldowns = (%d, %v), want (1, nil)", recovered, err)
	}
	afterRecover, _ := st.GetCredentialProfile(ctx, created.ID)
	if afterRecover.Status != store.CredStatusActive || afterRecover.CooldownUntil != nil || afterRecover.CooldownReason != "" {
		t.Fatalf("unexpected state after recover: %+v", afterRecover)
	}

	// List filter by provider and status.
	list, err := st.ListCredentialProfiles(ctx, store.CredentialProfileFilter{Provider: "claude", Status: store.CredStatusActive})
	if err != nil || len(list) != 1 {
		t.Fatalf("ListCredentialProfiles = (%d, %v), want 1", len(list), err)
	}

	// Delete.
	if err := st.DeleteCredentialProfile(ctx, created.ID); err != nil {
		t.Fatalf("DeleteCredentialProfile: %v", err)
	}
	if _, err := st.GetCredentialProfile(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}
}

// TestMutateCredentialProfileKeepsConcurrentWrites: a writer whose read is overtaken by
// another write (a rename while the refresher rotates the bundle) re-applies its change
// to the newer row instead of writing back what it read (AUTH-11).
func TestMutateCredentialProfileKeepsConcurrentWrites(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	p, err := st.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID: store.NewCredentialProfileID(), Name: "before", Provider: "claude",
		AuthType: store.CredAuthOAuthBundle, EncryptedPayload: "enc:v2:old",
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	got, err := store.MutateCredentialProfile(ctx, st, p.ID, func(cur *store.CredentialProfile) (bool, error) {
		calls++
		if calls == 1 {
			renamed := *cur
			renamed.Name = "after"
			if err := st.UpdateCredentialProfile(ctx, renamed); err != nil {
				t.Fatal(err)
			}
		}
		cur.EncryptedPayload = "enc:v2:rotated"
		return true, nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("MutateCredentialProfile = %v after %d calls; want success on the second", err, calls)
	}
	stored, _ := st.GetCredentialProfile(ctx, p.ID)
	if stored.Name != "after" || stored.EncryptedPayload != "enc:v2:rotated" || got.Version != stored.Version {
		t.Fatalf("stored = %q %q v%d (returned v%d); want the rename and the rotated payload both kept",
			stored.Name, stored.EncryptedPayload, stored.Version, got.Version)
	}
	if _, err := store.MutateCredentialProfile(ctx, st, "missing", func(*store.CredentialProfile) (bool, error) { return true, nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("mutate of a missing profile = %v, want ErrNotFound", err)
	}
}
