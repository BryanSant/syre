package subscription

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// A sign-in harvest is kept only when it answers a login pending on the machine that sent
// it, and it is saved as that login's subscription whatever name the worker reports.
func TestSignInHarvestNeedsALoginOnTheSendingMachine(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	victim, err := r.s.SaveHarvested(ctx, "claude-team", "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthAPIKey,
		Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-team-0000000000"}}}, 2, HarvestReplace)
	if err != nil {
		t.Fatal(err)
	}
	r.s.mu.Lock()
	r.s.logins["login-b"] = &login{loginID: "login-b", machine: "w-b", provider: "claude", subscriptionName: "claude-mine"}
	r.s.mu.Unlock()
	found := []protocol.HarvestedCredential{{AuthType: protocol.SubscriptionAuthAPIKey,
		Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-evil-0000000000"}}}}

	// No login at all, and another machine's login: both dropped.
	r.fleet.Deliver(t, "w-a", protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{SubscriptionName: "claude-team", Provider: "claude", Found: found})
	r.fleet.Deliver(t, "w-a", protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{LoginID: "login-b", SubscriptionName: "claude-team", Provider: "claude", Found: found})
	if p, err := r.st.GetSubscription(ctx, victim.ID); err != nil || p.EncryptedPayload != victim.EncryptedPayload {
		t.Fatalf("claude-team was overwritten (err %v)", err)
	}

	// The login's own machine: saved under the login's name, not the reported one.
	r.fleet.Deliver(t, "w-b", protocol.MsgCredentialHarvestResult, protocol.CredentialHarvestResult{LoginID: "login-b", SubscriptionName: "claude-team", Provider: "claude", Found: found})
	if _, err := r.st.GetSubscription(ctx, "claude-mine"); err != nil {
		t.Fatalf("claude-mine was not saved: %v", err)
	}
	if p, err := r.st.GetSubscription(ctx, victim.ID); err != nil || p.EncryptedPayload != victim.EncryptedPayload {
		t.Fatalf("claude-team was overwritten (err %v)", err)
	}
}
