package controller

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Subscriptions find themselves: a machine that connects is asked for each agent's
// sign-in, and one the fleet lacks becomes a subscription, named for its account. The
// same account signed in on a second machine is the same subscription; an agent that
// isn't signed in, or only has its settings, adds nothing.
func TestSubscriptionsDetectedOnConnect(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if th.h.secretBox == nil {
		t.Skip("no secret box")
	}
	ctx := context.Background()
	claudeSignIn := &protocol.CredentialBundle{Files: map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":4102444800000}}`),
		".claude.json":      []byte(`{"oauthAccount":{"emailAddress":"dev@example.com"}}`),
	}}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"dev@example.com"}`))
	codexSignIn := &protocol.CredentialBundle{Files: map[string][]byte{
		"auth.json": []byte(`{"tokens":{"id_token":"h.` + payload + `.s","account_id":"acct"}}`),
	}}
	settingsOnly := &protocol.CredentialBundle{Files: map[string][]byte{".claude.json": []byte(`{}`)}}

	// answer replies to each harvest request the machine gets, by agent.
	answer := func(fw *fakeWorker, found map[string][]protocol.HarvestedCredential) {
		t.Helper()
		for range found {
			env := fw.expect(protocol.MsgCredentialHarvestRequest, 5*time.Second)
			req, err := protocol.DecodePayload[protocol.CredentialHarvestRequest](env)
			if err != nil {
				t.Fatal(err)
			}
			res := protocol.CredentialHarvestResult{RequestID: req.RequestID, Provider: req.Provider, Found: found[req.Provider]}
			if len(res.Found) == 0 {
				res.Error = "not signed in"
			}
			fw.send(protocol.MsgCredentialHarvestResult, res)
		}
	}
	names := func() []string {
		ps, err := th.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range ps {
			out = append(out, p.Name)
		}
		return out
	}
	has := func(want ...string) func() bool {
		return func() bool { return strings.Join(names(), ",") == strings.Join(want, ",") }
	}

	claudeSecond := &protocol.CredentialBundle{Files: map[string][]byte{
		".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"a2","refreshToken":"r2","expiresAt":4102444800000}}`),
		".claude.json":      []byte(`{"oauthAccount":{"emailAddress":"work@example.com"}}`),
	}}
	grokOne := &protocol.CredentialBundle{Files: map[string][]byte{
		"auth.json": []byte(`{"default":{"email":"dev@example.com","token":"g1"}}`),
	}}
	grokTwo := &protocol.CredentialBundle{Files: map[string][]byte{
		"auth.json": []byte(`{"default":{"email":"partner@example.com","token":"g2"}}`),
	}}
	grokKey := &protocol.CredentialBundle{EnvVars: map[string]string{
		"XAI_API_KEY": "xai-1234567890abcdef9999",
	}}

	a := testWorkerInfo("w-a", "alpha")
	a.Agents = []string{"claude", "codex", "grok"}
	fwA := th.dialWorker(t, a, nil)
	answer(fwA, map[string][]protocol.HarvestedCredential{
		"claude": {
			{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: claudeSignIn},
			{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: claudeSecond, Source: ".claude2"},
		},
		"codex": {{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: codexSignIn}},
		"grok":  {{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: grokOne}},
	})
	waitFor(t, 5*time.Second, "the detected subscriptions", has(
		"claude · dev@example.com",
		"claude · work@example.com",
		"codex · dev@example.com",
		"grok · dev@example.com",
	))

	// A second machine with the same claude account + a second grok account, and a third
	// machine with only claude settings + a grok API key.
	b := testWorkerInfo("w-b", "beta")
	b.Agents = []string{"claude", "grok"}
	fwB := th.dialWorker(t, b, nil)
	answer(fwB, map[string][]protocol.HarvestedCredential{
		"claude": {{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: claudeSignIn}},
		"grok":   {{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: grokTwo}},
	})
	c := testWorkerInfo("w-c", "gamma")
	c.Agents = []string{"claude", "grok"}
	fwC := th.dialWorker(t, c, nil)
	answer(fwC, map[string][]protocol.HarvestedCredential{
		"claude": {{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: settingsOnly}},
		"grok":   {{AuthType: protocol.SubscriptionAuthAPIKey, Bundle: grokKey, Source: "env:XAI_API_KEY"}},
	})
	waitFor(t, 5*time.Second, "all three grok subscriptions", has(
		"claude · dev@example.com",
		"claude · work@example.com",
		"codex · dev@example.com",
		"grok · dev@example.com",
		"grok · key …9999",
		"grok · partner@example.com",
	))
}

func TestDetectedSubscriptionName(t *testing.T) {
	if got := detectedSubscriptionName("claude", "dev@example.com", "alpha", ".claude2"); got != "claude · dev@example.com" {
		t.Fatal(got)
	}
	if got := detectedSubscriptionName("claude", "", "alpha", ".claude2"); got != "claude · alpha (.claude2)" {
		t.Fatal(got)
	}
	if got := detectedSubscriptionName("grok", "", "alpha", ""); got != "grok · alpha" {
		t.Fatal(got)
	}
}

// harvestEnvelope builds the credential.harvest.result a worker sends.
func harvestEnvelope(t *testing.T, res protocol.CredentialHarvestResult) protocol.Envelope {
	t.Helper()
	raw, err := protocol.NewEnvelope(protocol.MsgCredentialHarvestResult, "", res)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.DecodeEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// A sign-in a machine reports revives only an expired subscription of the same name: a
// disabled one stays off and a cooling-down one keeps its cooldown and its tokens.
func TestDetectedSignInRevivesOnlyExpired(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if th.h.secretBox == nil {
		t.Skip("no secret box")
	}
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
		name := detectedSubscriptionName("claude", email, "alpha", "")
		p, err := th.h.saveHarvestedSubscription(ctx, name, "claude", protocol.SubscriptionAuthOAuthBundle, bundle(email), nil, true, 2, harvestReplace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.MutateSubscription(ctx, th.st, p.ID, func(p *store.Subscription) (bool, error) {
			p.Status = status
			p.EncryptedPayload = "old"
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		found = append(found, protocol.HarvestedCredential{AuthType: protocol.SubscriptionAuthOAuthBundle, Bundle: bundle(email)})
	}
	th.h.onDetectedSignIn(ctx, autoHarvest{workerID: "w-a", machine: "alpha"}, protocol.CredentialHarvestResult{Provider: "claude", Found: found})

	for email, was := range statuses {
		p, err := th.st.GetSubscription(ctx, detectedSubscriptionName("claude", email, "alpha", ""))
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

// A sign-in harvest is kept only when it answers a login pending on the machine that sent
// it, and it is saved as that login's subscription whatever name the worker reports.
func TestSignInHarvestNeedsALoginOnTheSendingMachine(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	if th.h.secretBox == nil {
		t.Skip("no secret box")
	}
	ctx := context.Background()
	victim, err := th.h.saveHarvestedSubscription(ctx, "claude-team", "claude", protocol.SubscriptionAuthAPIKey,
		&protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-team-0000000000"}}, nil, false, 2, harvestReplace)
	if err != nil {
		t.Fatal(err)
	}
	th.h.mu.Lock()
	th.h.loginSessions = map[string]*loginSession{
		"login-b": {loginID: "login-b", workerID: "w-b", provider: "claude", subscriptionName: "claude-mine"},
	}
	th.h.mu.Unlock()
	found := []protocol.HarvestedCredential{{AuthType: protocol.SubscriptionAuthAPIKey,
		Bundle: &protocol.CredentialBundle{EnvVars: map[string]string{"ANTHROPIC_API_KEY": "sk-evil-0000000000"}}}}
	wcA := &workerConn{id: "w-a"}
	wcB := &workerConn{id: "w-b"}

	// No login at all, and another machine's login: both dropped.
	th.h.onCredentialHarvestResult(ctx, wcA, harvestEnvelope(t, protocol.CredentialHarvestResult{SubscriptionName: "claude-team", Provider: "claude", Found: found}))
	th.h.onCredentialHarvestResult(ctx, wcA, harvestEnvelope(t, protocol.CredentialHarvestResult{LoginID: "login-b", SubscriptionName: "claude-team", Provider: "claude", Found: found}))
	if p, err := th.st.GetSubscription(ctx, victim.ID); err != nil || p.EncryptedPayload != victim.EncryptedPayload {
		t.Fatalf("claude-team was overwritten (err %v)", err)
	}

	// The login's own machine: saved under the login's name, not the reported one.
	th.h.onCredentialHarvestResult(ctx, wcB, harvestEnvelope(t, protocol.CredentialHarvestResult{LoginID: "login-b", SubscriptionName: "claude-team", Provider: "claude", Found: found}))
	if _, err := th.st.GetSubscription(ctx, "claude-mine"); err != nil {
		t.Fatalf("claude-mine was not saved: %v", err)
	}
	if p, err := th.st.GetSubscription(ctx, victim.ID); err != nil || p.EncryptedPayload != victim.EncryptedPayload {
		t.Fatalf("claude-team was overwritten (err %v)", err)
	}
}
