package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestUsageShareKey(t *testing.T) {
	ok := protocol.AgentAccount{Agent: "codex", Plan: "Plus", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK, Method: "oauth", Email: " Me@Example.com"}}
	same := ok
	same.Auth.Email = "me@example.com"
	same.Plan = "plus"
	if usageShareKey(ok) == "" || usageShareKey(ok) != usageShareKey(same) {
		t.Fatalf("keys differ: %q %q", usageShareKey(ok), usageShareKey(same))
	}
	team := same
	team.Plan = "team"
	if usageShareKey(team) == usageShareKey(same) {
		t.Fatal("a team plan and a personal plan of one email were matched")
	}
	for _, a := range []protocol.AgentAccount{
		{Agent: "codex", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}},                                             // no email
		{Agent: "codex", Auth: protocol.AgentAuthStatus{State: protocol.AuthLoggedOut, Email: "me@example.com"}},             // signed out
		{Agent: "codex", Auth: protocol.AgentAuthStatus{State: protocol.AuthOK, Method: "api_key", Email: "me@example.com"}}, // per key
	} {
		if k := usageShareKey(a); k != "" {
			t.Fatalf("%+v matched as %q", a.Auth, k)
		}
	}
}

func TestNewestReadingAndClaim(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	a := protocol.AgentAccount{Usage: []protocol.AgentRateLimit{
		{Window: "five_hour", ObservedAt: at(0)},
		{Window: "seven_day", ObservedAt: at(-time.Minute)},
		{Window: "monthly", ObservedAt: at(-time.Hour)}, // an older carried window
		{Window: "daily"},
	}}
	newest, usage := newestReading(a)
	if !newest.Equal(now) || len(usage) != 2 {
		t.Fatalf("newest %v usage %+v", newest, usage)
	}

	var s usageShares
	if !s.claim("k", now) || s.claim("k", now) || s.claim("k", now.Add(-time.Second)) {
		t.Fatal("a reading was passed on twice, or an echo was passed on")
	}
	if !s.claim("k", now.Add(time.Second)) {
		t.Fatal("a newer reading was not passed on")
	}
}

// Three machines signed in to one subscription: a fresh reading from one reaches the
// other two once, an echo of it doesn't go round again, and another subscription is
// left alone (SYR-SJ418).
func TestHubSharesUsageAcrossMachines(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	acct := func(id, email string, obs *time.Time, pct float64) protocol.AgentAccount {
		a := claudeAccount(id, true)
		a.Plan = "max"
		a.Auth.Method, a.Auth.Email = "oauth", email
		if obs != nil {
			a.Usage = []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: pct, State: "ok", ObservedAt: obs}}
		}
		return a
	}
	old := time.Now().Add(-time.Hour).UTC()
	w2 := cs.connectAgentWorker(t, "w2", "box2", acct("claude", "me@example.com", &old, 10))
	w3 := cs.connectAgentWorker(t, "w3", "box3", acct("claude2", "me@example.com", nil, 0))
	w4 := cs.connectAgentWorker(t, "w4", "box4", acct("claude", "someone@example.com", nil, 0))
	_ = w2.drain(protocol.MsgAgentUsageShared, 200*time.Millisecond)
	_ = w3.drain(protocol.MsgAgentUsageShared, 50*time.Millisecond)
	_ = w4.drain(protocol.MsgAgentUsageShared, 50*time.Millisecond)

	fresh := time.Now().UTC()
	w1 := cs.connectAgentWorker(t, "w1", "box1", acct("claude", "Me@Example.com", &fresh, 42))
	for _, w := range []*fakeWorker{w2, w3} {
		p, err := protocol.DecodePayload[protocol.AgentUsageShared](w.expect(protocol.MsgAgentUsageShared, 3*time.Second))
		if err != nil || p.FromWorker != "w1" || len(p.Usage) != 1 || p.Usage[0].UsedPercent != 42 {
			t.Fatalf("shared usage = %+v %v", p, err)
		}
		if (w == w3) != (p.AccountID == "claude2") {
			t.Fatalf("shared under the wrong account id: %+v", p)
		}
	}
	if got := w4.drain(protocol.MsgAgentUsageShared, 200*time.Millisecond); len(got) != 0 {
		t.Fatal("usage shared with another subscription")
	}
	// w2 echoes the reading back in its own report: it isn't passed on again.
	w2.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{acct("claude", "me@example.com", &fresh, 42)}})
	if got := w1.drain(protocol.MsgAgentUsageShared, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("an echoed reading was passed on again")
	}
	if got := w3.drain(protocol.MsgAgentUsageShared, 100*time.Millisecond); len(got) != 0 {
		t.Fatal("an echoed reading was passed on again")
	}
}
