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
