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
	t.Parallel()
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

// Every lease names a vaulted subscription: with no vault, no subscription for the agent,
// or a requested one that is missing or for another agent, there is nothing to run with.
// A chat's lease takes no run slot; a task's does.
func TestVaultLeaseErrorsAndSlots(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()

	bare := NewHub(th.st, nil)
	t.Cleanup(func() { _ = bare.Shutdown(context.Background()) })
	if l, err := bare.AcquireVaultLease(ctx, "claude", "", "task:x"); err == nil || l != nil {
		t.Fatalf("lease without a vault = (%v, %v), want an error", l, err)
	}

	if _, err := th.h.AcquireVaultLease(ctx, "claude", "", "task:none"); err == nil || !strings.Contains(err.Error(), "no Claude Code subscription") {
		t.Fatalf("no subscription: %v", err)
	}
	if _, err := th.h.chatVaultLease(ctx, "claude", ""); err == nil || !strings.Contains(err.Error(), "no Claude Code subscription") {
		t.Fatalf("chat, no subscription: %v", err)
	}
	addVaultProfile(t, th.h, "c1", "claude", "Claude 1", time.Now().UTC())
	addVaultProfile(t, th.h, "x1", "codex", "Codex 1", time.Now().UTC())
	if _, err := th.h.AcquireVaultLease(ctx, "claude", "nope", "task:missing"); err == nil || !strings.Contains(err.Error(), "not in the credential vault") {
		t.Fatalf("missing requested subscription: %v", err)
	}
	if _, err := th.h.chatVaultLease(ctx, "claude", "x1"); err == nil || !strings.Contains(err.Error(), "is for Codex") {
		t.Fatalf("requested subscription of another agent: %v", err)
	}

	chat, err := th.h.chatVaultLease(ctx, "claude", "")
	if err != nil || chat == nil || chat.ProfileID != "c1" || chat.EnvVars["SYRE_TEST_ACCOUNT"] != "c1" {
		t.Fatalf("chat lease = (%+v, %v)", chat, err)
	}
	if p, _ := th.st.GetCredentialProfile(ctx, "c1"); p.ActiveSlots != 0 {
		t.Fatalf("a chat lease took a run slot: %d", p.ActiveSlots)
	}
	task, err := th.h.AcquireVaultLease(ctx, "claude", "c1", "task:t1")
	if err != nil || task == nil || task.ProfileID != "c1" {
		t.Fatalf("task lease = (%+v, %v)", task, err)
	}
	if p, _ := th.st.GetCredentialProfile(ctx, "c1"); p.ActiveSlots != 1 {
		t.Fatalf("task lease slots = %d, want 1", p.ActiveSlots)
	}
	th.h.ReleaseVaultLease(ctx, "task:t1")
	if p, _ := th.st.GetCredentialProfile(ctx, "c1"); p.ActiveSlots != 0 {
		t.Fatalf("released slots = %d, want 0", p.ActiveSlots)
	}
}
