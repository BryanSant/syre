package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestVaultLeasePoolingFailoverAndPolicyDirective(t *testing.T) {
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	// Seed two sibling Claude profiles with OAuth refresh tokens.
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
	p1, err := srv.hub.saveHarvestedCredential(ctx, "claude-personal", "claude", store.CredAuthOAuthBundle, bundle1, nil, true, 2)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := srv.hub.saveHarvestedCredential(ctx, "claude-work", "claude", store.CredAuthOAuthBundle, bundle2, nil, true, 2)
	if err != nil {
		t.Fatal(err)
	}

	// Lease #1 picks one profile and strips refreshToken from worker lease.
	lease1, err := srv.hub.AcquireVaultLease(ctx, "claude", "", "task:t1")
	if err != nil || lease1 == nil {
		t.Fatalf("AcquireVaultLease #1 = (%v, %v)", lease1, err)
	}
	if strings.Contains(string(lease1.Files[".credentials.json"]), "secret-ref-") {
		t.Fatalf("worker lease leaked refreshToken")
	}

	// Lease #2 picks the OTHER profile (least-loaded first: 0 slots < 1 slot).
	lease2, err := srv.hub.AcquireVaultLease(ctx, "claude", "", "task:t2")
	if err != nil || lease2 == nil {
		t.Fatalf("AcquireVaultLease #2 = (%v, %v)", lease2, err)
	}
	if lease2.ProfileID == lease1.ProfileID {
		t.Fatalf("expected least-loaded sibling profile, both leases picked %s", lease1.ProfileID)
	}

	// Simulate 429 rate limit on task:t1 -> marks lease1's profile cooling_down and reports healthy sibling.
	resetAt := time.Now().UTC().Add(45 * time.Minute)
	hasSibling := srv.hub.HandleVaultRunFailure(ctx, "task:t1", protocol.ErrKindRateLimit, "429 limit reached", &resetAt)
	if !hasSibling {
		t.Fatalf("expected hasHealthySibling=true when sibling has free slot")
	}
	failedProf, _ := srv.store.GetCredentialProfile(ctx, lease1.ProfileID)
	if failedProf.Status != store.CredStatusCoolingDown || failedProf.CooldownUntil == nil {
		t.Fatalf("expected cooling_down with CooldownUntil, got %+v", failedProf)
	}

	// Requeued task:t3 immediately leases the healthy sibling (lease2's profile).
	lease3, err := srv.hub.AcquireVaultLease(ctx, "claude", "", "task:t3")
	if err != nil || lease3 == nil || lease3.ProfileID != lease2.ProfileID {
		t.Fatalf("expected failover lease onto %s, got (%v, %v)", lease2.ProfileID, lease3, err)
	}
	srv.hub.ReleaseVaultLease(ctx, "task:t2")
	srv.hub.ReleaseVaultLease(ctx, "task:t3")

	// set_policy provider.disable targeting claude-work disables it; ending the directive restores it.
	until := time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339)
	res, err := srv.hub.SetPolicy(ctx, SetPolicyInput{
		Target:    p2.Name,
		Directive: store.DirectiveProviderDisable,
		Until:     until,
		Reason:    "save work quota",
		Constraints: &PolicyConstraints{
			Scope: store.DirectiveScopeAccount,
		},
	})
	if err != nil || res.Applied == nil {
		t.Fatalf("SetPolicy provider.disable failed: res=%+v err=%v", res, err)
	}
	afterDisable, _ := srv.store.GetCredentialProfile(ctx, p2.ID)
	if afterDisable.Status != store.CredStatusCoolingDown {
		t.Fatalf("expected p2 cooling_down after set_policy, got %q", afterDisable.Status)
	}
	if _, err := srv.hub.EndDirective(ctx, res.Applied.ID); err != nil {
		t.Fatalf("EndDirective: %v", err)
	}
	afterEnd, _ := srv.store.GetCredentialProfile(ctx, p2.ID)
	if afterEnd.Status != store.CredStatusActive {
		t.Fatalf("expected p2 active after EndDirective, got %q", afterEnd.Status)
	}

	// Ensure p1 exists and is cleanable.
	_ = p1
}
