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
	answer := func(fw *fakeWorker, bundles map[string]*protocol.CredentialBundle) {
		t.Helper()
		for range bundles {
			env := fw.expect(protocol.MsgCredentialHarvestRequest, 5*time.Second)
			req, err := protocol.DecodePayload[protocol.CredentialHarvestRequest](env)
			if err != nil {
				t.Fatal(err)
			}
			res := protocol.CredentialHarvestResult{RequestID: req.RequestID, Provider: req.Provider, AuthType: "oauth_bundle", Bundle: bundles[req.Provider]}
			if res.Bundle == nil {
				res.Error = "not signed in"
			}
			fw.send(protocol.MsgCredentialHarvestResult, res)
		}
	}
	names := func() []string {
		ps, err := th.st.ListCredentialProfiles(ctx, store.CredentialProfileFilter{})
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

	a := testWorkerInfo("w-a", "alpha")
	a.Agents = []string{"claude", "codex", "grok"}
	fwA := th.dialWorker(t, a, nil)
	answer(fwA, map[string]*protocol.CredentialBundle{"claude": claudeSignIn, "codex": codexSignIn, "grok": nil})
	waitFor(t, 5*time.Second, "the detected subscriptions", has("claude · dev@example.com", "codex · dev@example.com"))

	// The same claude account on another machine, and a machine with only settings.
	b := testWorkerInfo("w-b", "beta")
	b.Agents = []string{"claude"}
	fwB := th.dialWorker(t, b, nil)
	answer(fwB, map[string]*protocol.CredentialBundle{"claude": claudeSignIn})
	c := testWorkerInfo("w-c", "gamma")
	c.Agents = []string{"claude"}
	fwC := th.dialWorker(t, c, nil)
	answer(fwC, map[string]*protocol.CredentialBundle{"claude": settingsOnly})
	time.Sleep(200 * time.Millisecond)
	if !has("claude · dev@example.com", "codex · dev@example.com")() {
		t.Fatalf("subscriptions after the other machines: %q", names())
	}
}

func TestDetectedSubscriptionName(t *testing.T) {
	if got := detectedSubscriptionName("claude", "dev@example.com", "alpha"); got != "claude · dev@example.com" {
		t.Fatal(got)
	}
	if got := detectedSubscriptionName("grok", "", "alpha"); got != "grok · alpha" {
		t.Fatal(got)
	}
}
