package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

func TestSubscriptionLeasePoolingFailoverAndPolicyDirective(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	// Seed two sibling Claude subscriptions with OAuth refresh tokens.
	bundle1 := &protocol.CredentialBundle{
		Files: map[string][]byte{
			".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"tok-1","refreshToken":"secret-ref-1"}}`),
		},
	}
	bundle2 := &protocol.CredentialBundle{
		Files: map[string][]byte{
			".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"tok-2","refreshToken":"secret-ref-2"}}`),
		},
	}
	p1, err := srv.hub.subscriptions.SaveHarvested(ctx, "claude-personal", "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: bundle1, RefreshSupported: true}, 2, subscription.HarvestReplace)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := srv.hub.subscriptions.SaveHarvested(ctx, "claude-work", "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: bundle2, RefreshSupported: true}, 2, subscription.HarvestReplace)
	if err != nil {
		t.Fatal(err)
	}

	// Lease #1 picks one subscription and strips refreshToken from worker lease.
	lease1, err := srv.hub.subscriptions.AcquireLease(ctx, "claude", "", "task:t1")
	if err != nil || lease1 == nil {
		t.Fatalf("AcquireLease #1 = (%v, %v)", lease1, err)
	}
	if strings.Contains(string(lease1.Files[".credentials.json"]), "secret-ref-") {
		t.Fatalf("worker lease leaked refreshToken")
	}

	// The person's order decides: the first subscription takes work while it has a free
	// slot, and only then does the next one.
	if lease1.SubscriptionID != p1.ID {
		t.Fatalf("lease #1 took %s, want the first subscription %s", lease1.SubscriptionID, p1.ID)
	}
	lease2, err := srv.hub.subscriptions.AcquireLease(ctx, "claude", "", "task:t2")
	if err != nil || lease2 == nil || lease2.SubscriptionID != p1.ID {
		t.Fatalf("AcquireLease #2 = (%v, %v), want the first subscription again", lease2, err)
	}
	lease2b, err := srv.hub.subscriptions.AcquireLease(ctx, "claude", "", "task:t2b")
	if err != nil || lease2b == nil || lease2b.SubscriptionID != p2.ID {
		t.Fatalf("AcquireLease with the first full = (%v, %v), want the next subscription %s", lease2b, err, p2.ID)
	}
	srv.hub.subscriptions.ReleaseLease(ctx, "task:t2b")
	// Reordered, the other one is first.
	if err := srv.hub.subscriptions.Reorder(ctx, []string{p2.ID, p1.ID}); err != nil {
		t.Fatal(err)
	}
	srv.hub.subscriptions.ReleaseLease(ctx, "task:t2")
	if l, err := srv.hub.subscriptions.AcquireLease(ctx, "claude", "", "task:t2c"); err != nil || l.SubscriptionID != p2.ID {
		t.Fatalf("after the reorder = (%v, %v), want %s", l, err, p2.ID)
	}
	srv.hub.subscriptions.ReleaseLease(ctx, "task:t2c")
	if err := srv.hub.subscriptions.Reorder(ctx, []string{p1.ID}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a reorder that leaves one out = %v, want a conflict", err)
	}
	if err := srv.hub.subscriptions.Reorder(ctx, []string{p1.ID, p2.ID}); err != nil {
		t.Fatal(err)
	}

	// Simulate 429 rate limit on task:t1 -> marks lease1's subscription cooling_down and reports healthy sibling.
	resetAt := time.Now().UTC().Add(45 * time.Minute)
	hasSibling := srv.hub.subscriptions.HandleRunFailure(ctx, "task:t1", protocol.ErrKindRateLimit, "429 limit reached", &resetAt)
	if !hasSibling {
		t.Fatalf("expected hasHealthySibling=true when sibling has free slot")
	}
	failedSub, _ := srv.store.GetSubscription(ctx, lease1.SubscriptionID)
	if failedSub.Status != protocol.SubscriptionStatusCoolingDown || failedSub.CooldownUntil == nil {
		t.Fatalf("expected cooling_down with CooldownUntil, got %+v", failedSub)
	}

	// Requeued task:t3 immediately leases the next subscription in the order.
	lease3, err := srv.hub.subscriptions.AcquireLease(ctx, "claude", "", "task:t3")
	if err != nil || lease3 == nil || lease3.SubscriptionID != p2.ID {
		t.Fatalf("expected failover lease onto %s, got (%v, %v)", p2.ID, lease3, err)
	}
	srv.hub.subscriptions.ReleaseLease(ctx, "task:t3")

	// set_policy provider.disable targeting claude-work disables it; ending the directive restores it.
	until := time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339)
	res, err := srv.hub.directives.SetPolicy(ctx, fleetapi.SetPolicyInput{
		Target:    p2.Name,
		Directive: store.DirectiveProviderDisable,
		Until:     until,
		Reason:    "save work quota",
		Constraints: &fleetapi.PolicyConstraints{
			Scope: store.DirectiveScopeAccount,
		},
	})
	if err != nil || res.Applied == nil {
		t.Fatalf("SetPolicy provider.disable failed: res=%+v err=%v", res, err)
	}
	afterDisable, _ := srv.store.GetSubscription(ctx, p2.ID)
	if afterDisable.Status != protocol.SubscriptionStatusCoolingDown {
		t.Fatalf("expected p2 cooling_down after set_policy, got %q", afterDisable.Status)
	}
	if _, err := srv.hub.directives.End(ctx, res.Applied.ID); err != nil {
		t.Fatalf("EndDirective: %v", err)
	}
	afterEnd, _ := srv.store.GetSubscription(ctx, p2.ID)
	if afterEnd.Status != protocol.SubscriptionStatusActive {
		t.Fatalf("expected p2 active after EndDirective, got %q", afterEnd.Status)
	}

	// Ensure p1 exists and is cleanable.
	_ = p1
}

// Every lease names a subscription: with no secret box, no subscription for the agent,
// or a requested one that is missing or for another agent, there is nothing to run with.
// A chat's lease takes no run slot; a task's does.
func TestSubscriptionLeaseErrorsAndSlots(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()

	bare := NewHub(th.st, nil)
	t.Cleanup(func() { _ = bare.Shutdown(context.Background()) })
	if l, err := bare.subscriptions.AcquireLease(ctx, "claude", "", "task:x"); err == nil || l != nil {
		t.Fatalf("lease without a secret box = (%v, %v), want an error", l, err)
	}

	if _, err := th.h.subscriptions.AcquireLease(ctx, "claude", "", "task:none"); err == nil || !strings.Contains(err.Error(), "no Claude Code subscription") {
		t.Fatalf("no subscription: %v", err)
	}
	if _, err := th.h.subscriptions.ChatLease(ctx, "claude", ""); err == nil || !strings.Contains(err.Error(), "no Claude Code subscription") {
		t.Fatalf("chat, no subscription: %v", err)
	}
	addSubscription(t, th.h, "c1", "claude", "Claude 1", time.Now().UTC())
	addSubscription(t, th.h, "x1", "codex", "Codex 1", time.Now().UTC())
	if _, err := th.h.subscriptions.AcquireLease(ctx, "claude", "nope", "task:missing"); err == nil || !strings.Contains(err.Error(), "there is no subscription") {
		t.Fatalf("missing requested subscription: %v", err)
	}
	if _, err := th.h.subscriptions.ChatLease(ctx, "claude", "x1"); err == nil || !strings.Contains(err.Error(), "is for Codex") {
		t.Fatalf("requested subscription of another agent: %v", err)
	}

	chat, err := th.h.subscriptions.ChatLease(ctx, "claude", "")
	if err != nil || chat == nil || chat.SubscriptionID != "c1" || chat.EnvVars["SYRE_TEST_ACCOUNT"] != "c1" {
		t.Fatalf("chat lease = (%+v, %v)", chat, err)
	}
	if p, _ := th.st.GetSubscription(ctx, "c1"); p.ActiveSlots != 0 {
		t.Fatalf("a chat lease took a run slot: %d", p.ActiveSlots)
	}
	task, err := th.h.subscriptions.AcquireLease(ctx, "claude", "c1", "task:t1")
	if err != nil || task == nil || task.SubscriptionID != "c1" {
		t.Fatalf("task lease = (%+v, %v)", task, err)
	}
	if p, _ := th.st.GetSubscription(ctx, "c1"); p.ActiveSlots != 1 {
		t.Fatalf("task lease slots = %d, want 1", p.ActiveSlots)
	}
	th.h.subscriptions.ReleaseLease(ctx, "task:t1")
	if p, _ := th.st.GetSubscription(ctx, "c1"); p.ActiveSlots != 0 {
		t.Fatalf("released slots = %d, want 0", p.ActiveSlots)
	}
}
