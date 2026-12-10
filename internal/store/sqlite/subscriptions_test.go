package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestSubscriptionsCRUDAndSlots(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	exp := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	if _, err := st.CreateSubscription(ctx, store.Subscription{Name: "no-id", Provider: "claude", AuthType: protocol.SubscriptionAuthAPIKey, EncryptedPayload: "enc:v2:x"}); err == nil {
		t.Fatal("a subscription without an id was stored")
	}
	created, err := st.CreateSubscription(ctx, store.Subscription{
		ID:                 store.NewSubscriptionID(),
		Name:               "claude-personal",
		Provider:           "claude",
		AuthType:           protocol.SubscriptionAuthOAuthBundle,
		EncryptedPayload:   "enc:v2:opaque-ciphertext",
		ExpiresAt:          &exp,
		RefreshSupported:   true,
		MaxConcurrentSlots: 2,
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if created.Status != protocol.SubscriptionStatusActive {
		t.Fatalf("status = %q, want active", created.Status)
	}

	// Duplicate name fails with ErrConflict.
	_, err = st.CreateSubscription(ctx, store.Subscription{
		ID:               store.NewSubscriptionID(),
		Name:             "claude-personal",
		Provider:         "claude",
		AuthType:         protocol.SubscriptionAuthAPIKey,
		EncryptedPayload: "enc:v2:other",
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate name err = %v, want ErrConflict", err)
	}

	// Lookup by ID and by Name.
	gotByID, err := st.GetSubscription(ctx, created.ID)
	if err != nil || gotByID.Name != "claude-personal" || !gotByID.RefreshSupported {
		t.Fatalf("GetSubscription(id) = %+v, err=%v", gotByID, err)
	}
	gotByName, err := st.GetSubscription(ctx, "claude-personal")
	if err != nil || gotByName.ID != created.ID {
		t.Fatalf("GetSubscription(name) = %+v, err=%v", gotByName, err)
	}

	// Atomic slot acquire up to max_concurrent_slots=2.
	for i := 0; i < 2; i++ {
		ok, err := st.AcquireSubscriptionSlot(ctx, created.ID)
		if err != nil || !ok {
			t.Fatalf("AcquireSubscriptionSlot #%d = (%v, %v), want (true, nil)", i+1, ok, err)
		}
	}
	ok, err := st.AcquireSubscriptionSlot(ctx, created.ID)
	if err != nil || ok {
		t.Fatalf("AcquireSubscriptionSlot #3 = (%v, %v), want (false, nil)", ok, err)
	}

	// Release one slot and re-acquire.
	if err := st.ReleaseSubscriptionSlot(ctx, created.ID); err != nil {
		t.Fatalf("ReleaseSubscriptionSlot: %v", err)
	}
	ok, err = st.AcquireSubscriptionSlot(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("AcquireSubscriptionSlot after release = (%v, %v), want (true, nil)", ok, err)
	}

	// ResetAllSubscriptionActiveSlots zeroes active_slots.
	if err := st.ResetAllSubscriptionActiveSlots(ctx); err != nil {
		t.Fatalf("ResetAllSubscriptionActiveSlots: %v", err)
	}
	afterReset, _ := st.GetSubscription(ctx, created.ID)
	if afterReset.ActiveSlots != 0 {
		t.Fatalf("ActiveSlots after reset = %d, want 0", afterReset.ActiveSlots)
	}

	// Cooldown transition + automatic recovery.
	coolUntil := time.Now().UTC().Add(-1 * time.Minute)
	afterReset.Status = protocol.SubscriptionStatusCoolingDown
	afterReset.CooldownUntil = &coolUntil
	afterReset.CooldownReason = "5-hour usage limit reached"
	if err := st.UpdateSubscription(ctx, afterReset); err != nil {
		t.Fatalf("UpdateSubscription: %v", err)
	}
	// A cooling-down subscription still has run slots (the hub decides when to use one);
	// an expired one has none.
	ok, err = st.AcquireSubscriptionSlot(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("AcquireSubscriptionSlot while cooling_down = (%v, %v), want (true, nil)", ok, err)
	}
	if err := st.ReleaseSubscriptionSlot(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	// A write based on an older read of the row is refused, not applied over the newer one.
	if err := st.UpdateSubscription(ctx, afterReset); !errors.Is(err, store.ErrStale) {
		t.Fatalf("UpdateSubscription from a stale read = %v, want ErrStale", err)
	}
	cooling, _ := st.GetSubscription(ctx, created.ID)
	expired := cooling
	expired.Status = protocol.SubscriptionStatusExpired
	if err := st.UpdateSubscription(ctx, expired); err != nil {
		t.Fatalf("UpdateSubscription: %v", err)
	}
	if ok, err = st.AcquireSubscriptionSlot(ctx, created.ID); err != nil || ok {
		t.Fatalf("AcquireSubscriptionSlot while expired = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.MutateSubscription(ctx, st, created.ID, func(p *store.Subscription) (bool, error) {
		p.Status, p.CooldownUntil, p.CooldownReason = cooling.Status, cooling.CooldownUntil, cooling.CooldownReason
		return true, nil
	}); err != nil {
		t.Fatalf("MutateSubscription: %v", err)
	}
	recovered, err := st.RecoverExpiredSubscriptionCooldowns(ctx, time.Now().UTC())
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverExpiredSubscriptionCooldowns = (%d, %v), want (1, nil)", recovered, err)
	}
	afterRecover, _ := st.GetSubscription(ctx, created.ID)
	if afterRecover.Status != protocol.SubscriptionStatusActive || afterRecover.CooldownUntil != nil || afterRecover.CooldownReason != "" {
		t.Fatalf("unexpected state after recover: %+v", afterRecover)
	}

	// List filter by provider and status.
	list, err := st.ListSubscriptions(ctx, store.SubscriptionFilter{Provider: "claude", Status: protocol.SubscriptionStatusActive})
	if err != nil || len(list) != 1 {
		t.Fatalf("ListSubscriptions = (%d, %v), want 1", len(list), err)
	}

	// Delete.
	if err := st.DeleteSubscription(ctx, created.ID); err != nil {
		t.Fatalf("DeleteSubscription: %v", err)
	}
	if _, err := st.GetSubscription(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}
}

// TestMutateSubscriptionKeepsConcurrentWrites: a writer whose read is overtaken by
// another write (a rename while the refresher rotates the bundle) re-applies its change
// to the newer row instead of writing back what it read (AUTH-11).
func TestMutateSubscriptionKeepsConcurrentWrites(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	p, err := st.CreateSubscription(ctx, store.Subscription{
		ID: store.NewSubscriptionID(), Name: "before", Provider: "claude",
		AuthType: protocol.SubscriptionAuthOAuthBundle, EncryptedPayload: "enc:v2:old",
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	got, err := store.MutateSubscription(ctx, st, p.ID, func(cur *store.Subscription) (bool, error) {
		calls++
		if calls == 1 {
			renamed := *cur
			renamed.Name = "after"
			if err := st.UpdateSubscription(ctx, renamed); err != nil {
				t.Fatal(err)
			}
		}
		cur.EncryptedPayload = "enc:v2:rotated"
		return true, nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("MutateSubscription = %v after %d calls; want success on the second", err, calls)
	}
	stored, _ := st.GetSubscription(ctx, p.ID)
	if stored.Name != "after" || stored.EncryptedPayload != "enc:v2:rotated" || got.Version != stored.Version {
		t.Fatalf("stored = %q %q v%d (returned v%d); want the rename and the rotated payload both kept",
			stored.Name, stored.EncryptedPayload, stored.Version, got.Version)
	}
	if _, err := store.MutateSubscription(ctx, st, "missing", func(*store.Subscription) (bool, error) { return true, nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("mutate of a missing subscription = %v, want ErrNotFound", err)
	}
}

// Two writes from one read in one clock tick: the second is refused, because the row's
// version (not its updated_at, which both carry) moved under it. A slot taken in between
// moves the version too.
func TestUpdateSubscriptionInOneClockTickIsRefused(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	p, err := st.CreateSubscription(ctx, store.Subscription{
		ID: store.NewSubscriptionID(), Name: "tick", Provider: "claude",
		AuthType: protocol.SubscriptionAuthAPIKey, EncryptedPayload: "enc:v2:x",
	})
	if err != nil {
		t.Fatal(err)
	}
	read, err := st.GetSubscription(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	tick := read.UpdatedAt
	first, second := read, read
	first.Name = "first"
	if err := st.updateSubscriptionAt(ctx, first, tick); err != nil {
		t.Fatal(err)
	}
	second.CooldownReason = "second"
	if err := st.updateSubscriptionAt(ctx, second, tick); !errors.Is(err, store.ErrStale) {
		t.Fatalf("a second write from the same read in the same tick = %v, want ErrStale", err)
	}

	read, err = st.GetSubscription(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.AcquireSubscriptionSlot(ctx, p.ID); err != nil || !ok {
		t.Fatalf("AcquireSubscriptionSlot = (%v, %v)", ok, err)
	}
	read.Name = "over-a-slot"
	if err := st.updateSubscriptionAt(ctx, read, read.UpdatedAt); !errors.Is(err, store.ErrStale) {
		t.Fatalf("a write from a read before a slot was taken = %v, want ErrStale", err)
	}
	stored, _ := st.GetSubscription(ctx, p.ID)
	if stored.Name != "first" || stored.CooldownReason != "" || stored.ActiveSlots != 1 {
		t.Fatalf("stored = %q %q slots=%d; want the first write and the slot only", stored.Name, stored.CooldownReason, stored.ActiveSlots)
	}
}

// A new subscription goes last, the list is in the person's order, and a reorder names
// every subscription exactly once.
func TestSubscriptionsOrder(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	var ids []string
	for _, name := range []string{"zeta", "alpha", "mid"} {
		p, err := st.CreateSubscription(ctx, store.Subscription{
			ID: store.NewSubscriptionID(), Name: name, Provider: "claude",
			AuthType: protocol.SubscriptionAuthAPIKey, EncryptedPayload: "enc:v2:x",
			DefaultModel: "opus", DefaultEffort: "high",
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.Position != len(ids)+1 {
			t.Fatalf("%s position = %d, want %d", name, p.Position, len(ids)+1)
		}
		ids = append(ids, p.ID)
	}
	order := func() []string {
		t.Helper()
		list, err := st.ListSubscriptions(ctx, store.SubscriptionFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range list {
			if p.DefaultModel != "opus" || p.DefaultEffort != "high" {
				t.Fatalf("defaults of %s = %q %q", p.Name, p.DefaultModel, p.DefaultEffort)
			}
			out = append(out, p.Name)
		}
		return out
	}
	if got := order(); !slices.Equal(got, []string{"zeta", "alpha", "mid"}) {
		t.Fatalf("order = %v, want the order they were added in", got)
	}
	if err := st.ReorderSubscriptions(ctx, []string{ids[2], ids[0], ids[1]}); err != nil {
		t.Fatal(err)
	}
	if got := order(); !slices.Equal(got, []string{"mid", "zeta", "alpha"}) {
		t.Fatalf("order after the reorder = %v", got)
	}
	for name, bad := range map[string][]string{
		"one left out": {ids[0], ids[1]},
		"one twice":    {ids[0], ids[0], ids[1]},
		"an unknown":   {ids[0], ids[1], "nope"},
	} {
		if err := st.ReorderSubscriptions(ctx, bad); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("%s: %v, want a conflict", name, err)
		}
	}
	if got := order(); !slices.Equal(got, []string{"mid", "zeta", "alpha"}) {
		t.Fatalf("a refused reorder changed the order: %v", got)
	}
	// The default model and effort are kept by an update.
	p, _ := st.GetSubscription(ctx, ids[0])
	p.DefaultModel, p.DefaultEffort = "", ""
	if err := st.UpdateSubscription(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetSubscription(ctx, ids[0]); got.DefaultModel != "" || got.Position != 2 {
		t.Fatalf("after the update: %+v", got)
	}
}
