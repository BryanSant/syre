package subscription

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestDetectedName(t *testing.T) {
	t.Parallel()
	if got := detectedName("claude", "dev@example.com", "alpha", ".claude2"); got != "claude · dev@example.com" {
		t.Fatal(got)
	}
	if got := detectedName("claude", "", "alpha", ".claude2"); got != "claude · alpha (.claude2)" {
		t.Fatal(got)
	}
	if got := detectedName("grok", "", "alpha", ""); got != "grok · alpha" {
		t.Fatal(got)
	}
}

// A sign-in a machine reports revives only an expired subscription of the same name: a
// disabled one stays off and a cooling-down one keeps its cooldown and its tokens.
func TestDetectedSignInRevivesOnlyExpired(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := context.Background()
	bundle := func(email string) *protocol.CredentialBundle {
		return &protocol.CredentialBundle{Files: map[string][]byte{
			".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":4102444800000}}`),
			".claude.json":      []byte(`{"oauthAccount":{"emailAddress":"` + email + `"}}`),
		}}
	}
	statuses := map[string]protocol.SubscriptionStatus{
		"off@example.com":     protocol.SubscriptionStatusDisabled,
		"cool@example.com":    protocol.SubscriptionStatusCoolingDown,
		"expired@example.com": protocol.SubscriptionStatusExpired,
	}
	var found []protocol.HarvestedCredential
	for email, status := range statuses {
		name := detectedName("claude", email, "alpha", "")
		p, err := r.s.SaveHarvested(ctx, name, "claude", protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: bundle(email), RefreshSupported: true}, 2, HarvestReplace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MutateSubscription(ctx, r.st, p.ID, func(p *store.Subscription) (bool, error) {
			p.Status = status
			p.EncryptedPayload = "old"
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		found = append(found, protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: bundle(email)})
	}
	r.s.onDetectedSignIn(ctx, autoHarvest{workerID: "w-a", machine: "alpha"}, protocol.CredentialHarvestResult{Provider: "claude", Found: found})

	for email, was := range statuses {
		p, err := r.st.GetSubscription(ctx, detectedName("claude", email, "alpha", ""))
		if err != nil {
			t.Fatal(err)
		}
		want, rotated := was, false
		if was == protocol.SubscriptionStatusExpired {
			want, rotated = protocol.SubscriptionStatusActive, true
		}
		if p.Status != want || (p.EncryptedPayload != "old") != rotated {
			t.Errorf("%s (was %s): status %s, rotated %v; want %s, rotated %v", email, was, p.Status, p.EncryptedPayload != "old", want, rotated)
		}
	}
}
