package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func TestAskUserImpactValidationAndStoreRoundTrip(t *testing.T) {
	t.Parallel()
	base := askUserInput{
		Question: "Drop the legacy index?",
		Context:  "Ticket SYR-6J16V touches questions table.",
		WhyNow:   "Need to choose before writing SQL.",
		Options: []askOption{
			{Label: "Yes", Consequence: "Removes unused index", Recommended: true},
			{Label: "No", Consequence: "Keeps index"},
		},
		Rationale: "Index is never read.",
	}

	// Empty impact defaults to medium and passes validation.
	if err := validateAsk(normalizeAskInput(base)); err != nil {
		t.Fatalf("empty impact should pass: %v", err)
	}
	// Valid levels (case-insensitive / trimmed) pass.
	for _, raw := range []string{"low", "MEDIUM", " high "} {
		in := base
		in.Impact = raw
		norm := normalizeAskInput(in)
		if err := validateAsk(norm); err != nil {
			t.Fatalf("impact %q should pass: %v", raw, err)
		}
		if norm.Impact != strings.ToLower(strings.TrimSpace(raw)) {
			t.Fatalf("normalized impact = %q, want %q", norm.Impact, strings.ToLower(strings.TrimSpace(raw)))
		}
	}
	// Invalid impact is rejected cleanly.
	bad := base
	bad.Impact = "critical"
	verr := validateAsk(normalizeAskInput(bad))
	if verr == nil || !strings.Contains(verr.Error(), "impact") {
		t.Fatalf("expected impact validation error, got %v", verr)
	}

	// Store round-trip (Create, Get, Update) + EffectiveImpact().
	cs := newChatServer(t)
	ctx := context.Background()
	q, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID:        "c1",
		Kind:          store.QuestionKindQuestion,
		Source:        store.QuestionSourceAskUser,
		Prompt:        "Schema change?",
		Impact:        store.QuestionImpactHigh,
		Reversibility: store.QuestionReversibilityHardToReverse,
		Blocks:        []string{"tk-1", "tk-2"},
		Status:        store.QuestionOpen,
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	got, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if got.Impact != store.QuestionImpactHigh || got.Reversibility != store.QuestionReversibilityHardToReverse {
		t.Fatalf("got impact=%q reversibility=%q, want high/hard_to_reverse", got.Impact, got.Reversibility)
	}
	if got.EffectiveImpact() != store.QuestionImpactHigh {
		t.Fatalf("EffectiveImpact = %q, want high", got.EffectiveImpact())
	}

	got.Impact = ""
	if err := cs.st.UpdateQuestion(ctx, got); err != nil {
		t.Fatalf("UpdateQuestion: %v", err)
	}
	updated, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion after update: %v", err)
	}
	if updated.Impact != "" || updated.EffectiveImpact() != store.QuestionImpactMedium {
		t.Fatalf("after clear: impact=%q effective=%q, want ''/medium", updated.Impact, updated.EffectiveImpact())
	}
}

func TestRankDeterministicQueueOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ptr := func(d time.Duration) *time.Time {
		tm := now.Add(d)
		return &tm
	}
	mk := func(id string, fn func(*QuestionView)) QuestionView {
		v := QuestionView{
			Question: store.Question{
				ID:           id,
				SID:          "q-" + id,
				Status:       store.QuestionOpen,
				BlockedSince: now.Add(-5 * time.Minute),
				CreatedAt:    now.Add(-5 * time.Minute),
				UpdatedAt:    now.Add(-5 * time.Minute),
			},
		}
		if fn != nil {
			fn(&v)
		}
		return v
	}

	views := []QuestionView{
		// Closed items (bucket 2): newest UpdatedAt first.
		mk("closed-old", func(v *QuestionView) {
			v.Status = store.QuestionAnswered
			v.Impact = store.QuestionImpactHigh
			v.Blocks = []string{"tk-1", "tk-2", "tk-3"}
			v.UpdatedAt = now.Add(-10 * time.Minute)
		}),
		mk("closed-new", func(v *QuestionView) {
			v.Status = store.QuestionAnswered
			v.UpdatedAt = now.Add(-1 * time.Minute)
		}),
		// Snoozed item (bucket 1): after all active pending items even if high impact + blocks + countdown.
		mk("snoozed", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
			v.Blocks = []string{"tk-1", "tk-2", "tk-3", "tk-4"}
			v.SnoozedUntil = ptr(30 * time.Minute)
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(10 * time.Second)}
		}),
		// Tier 4: Wait age (oldest first) + CreatedAt fallback when BlockedSince is zero.
		mk("low-young", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = now.Add(-2 * time.Minute)
		}),
		mk("low-old-created", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.BlockedSince = time.Time{}
			v.CreatedAt = now.Add(-20 * time.Minute)
		}),
		// Tier 3: Impact & reversibility (high > medium/"" > low; hard_to_reverse > reversible/"").
		mk("med-rev", func(v *QuestionView) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("med-default-older", func(v *QuestionView) {
			v.Impact = "" // treated as medium
			v.BlockedSince = now.Add(-10 * time.Minute)
		}),
		mk("med-hard", func(v *QuestionView) {
			v.Impact = store.QuestionImpactMedium
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		mk("high-rev", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityReversible
		}),
		mk("high-hard", func(v *QuestionView) {
			v.Impact = store.QuestionImpactHigh
			v.Reversibility = store.QuestionReversibilityHardToReverse
		}),
		// Held countdown does NOT win Tier 1 — falls through to Tier 3 (medium/reversible).
		mk("held-timer", func(v *QuestionView) {
			v.BlockedSince = now.Add(-1 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
				HeldAt:    ptr(-10 * time.Second),
			}
		}),
		// Hard-stop permission does NOT win Tier 1 even if Delegation is present.
		mk("hard-stop", func(v *QuestionView) {
			v.HardStop = true
			v.BlockedSince = now.Add(-3 * time.Minute)
			v.Delegation = &store.QuestionDelegation{
				State:     store.DelegationDecided,
				DeliverAt: ptr(5 * time.Second),
			}
		}),
		// Tier 2: Downstream blast radius (len(Blocks) descending).
		mk("blocks-1-low", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"tk-1"}
		}),
		mk("blocks-3-low", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Blocks = []string{"tk-1", "tk-2", "tk-3"}
		}),
		// Tier 1: Active unheld countdowns first, soonest expiry first.
		mk("countdown-90s", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(90 * time.Second)}
		}),
		mk("countdown-20s", func(v *QuestionView) {
			v.Impact = store.QuestionImpactLow
			v.Delegation = &store.QuestionDelegation{State: store.DelegationDecided, DeliverAt: ptr(20 * time.Second)}
		}),
	}

	sortQueue(views, now)

	var got []string
	for _, v := range views {
		got = append(got, v.ID)
	}
	want := []string{
		// Tier 1: imminent unheld countdowns (soonest first)
		"countdown-20s",
		"countdown-90s",
		// Tier 2: downstream blast radius (more blocks first)
		"blocks-3-low",
		"blocks-1-low",
		// Tier 3: impact & reversibility
		"high-hard",
		"high-rev",
		"med-hard",
		// Tier 4: wait age among medium/reversible (10m, 5m, 3m, 1m)
		"med-default-older",
		"med-rev",
		"hard-stop",
		"held-timer",
		// Low impact sorted by wait age (20m via CreatedAt fallback, then 2m)
		"low-old-created",
		"low-young",
		// Snoozed pending after active pending
		"snoozed",
		// Closed after pending (newest UpdatedAt first)
		"closed-new",
		"closed-old",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sortQueue order mismatch:\n got: %v\nwant: %v", got, want)
	}
}
