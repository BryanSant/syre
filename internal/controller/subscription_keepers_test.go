package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// connectWithAgents connects a fake worker with exactly agents installed.
func (th *testHub) connectWithAgents(t *testing.T, id, name string, agents ...string) *fakeWorker {
	t.Helper()
	info := testWorkerInfo(id, name)
	info.Agents = agents
	fw := th.dialWorker(t, info, nil)
	waitFor(t, 5*time.Second, "worker "+id+" to connect", func() bool { return th.h.IsWorkerConnected(id) })
	return fw
}

// expectKeep returns the subscription ids of the next credential.keep fw gets, sorted.
func expectKeep(t *testing.T, fw *fakeWorker) []string {
	t.Helper()
	k, err := protocol.DecodePayload[protocol.CredentialKeep](fw.expect(protocol.MsgCredentialKeep, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range k.Leases {
		out = append(out, l.SubscriptionID)
	}
	slices.Sort(out)
	return out
}

func setSubscriptionStatus(t *testing.T, st store.Store, id string, status protocol.SubscriptionStatus, reason string) {
	t.Helper()
	p, err := st.GetSubscription(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	p.Status, p.CooldownReason = status, reason
	if err := st.UpdateSubscription(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// Every subscription that isn't disabled gets one keeper among the connected machines
// with its CLI installed; a keeper stays while it's connected, a disconnect moves what
// it kept, and a machine is sent its set only when the set changes.
func TestSubscriptionKeeperAssignment(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.hostname = func() string { return "hub-host" }
	ctx := context.Background()
	now := time.Now().UTC()
	addSubscription(t, th.h, "c1", "claude", "Claude 1", now)
	addSubscription(t, th.h, "x1", "codex", "Codex 1", now)
	addSubscription(t, th.h, "g1", "grok", "Grok 1", now)
	addSubscription(t, th.h, "off", "claude", "Claude off", now)
	setSubscriptionStatus(t, th.st, "off", protocol.SubscriptionStatusDisabled, "")

	// The only machine with claude keeps the claude subscription; nobody has grok.
	beta := th.connectWithAgents(t, "w-beta", "beta", "claude")
	if got := expectKeep(t, beta); !slices.Equal(got, []string{"c1"}) {
		t.Fatalf("beta keeps %v, want [c1]", got)
	}
	// A machine that sorts first doesn't take c1 over: keepers are sticky.
	alpha := th.connectWithAgents(t, "w-alpha", "alpha", "claude", "codex")
	if got := expectKeep(t, alpha); !slices.Equal(got, []string{"x1"}) {
		t.Fatalf("alpha keeps %v, want [x1]", got)
	}
	waitKeepers(t, th.h, "c1", "x1")
	if k := th.h.subscriptions.KeeperOf("c1"); k != "w-beta" {
		t.Fatalf("c1 keeper = %q, want w-beta (sticky)", k)
	}
	for _, id := range []string{"g1", "off"} {
		if k := th.h.subscriptions.KeeperOf(id); k != "" {
			t.Fatalf("%s kept by %q; want no keeper", id, k)
		}
	}

	// Nothing changed: nobody is sent anything again. (Hellos racing each other may
	// have sent a set twice; let those through first.)
	beta.drain(protocol.MsgCredentialKeep, 200*time.Millisecond)
	alpha.drain(protocol.MsgCredentialKeep, 50*time.Millisecond)
	th.h.subscriptions.AssignKeepers(ctx)
	if got := beta.drain(protocol.MsgCredentialKeep, 200*time.Millisecond); len(got) != 0 {
		t.Fatalf("beta resent an unchanged set (%d)", len(got))
	}
	if got := alpha.drain(protocol.MsgCredentialKeep, 50*time.Millisecond); len(got) != 0 {
		t.Fatalf("alpha resent an unchanged set (%d)", len(got))
	}

	// The keeper leaves: c1 moves to the other machine with claude.
	beta.close()
	if got := expectKeep(t, alpha); !slices.Equal(got, []string{"c1", "x1"}) {
		t.Fatalf("alpha keeps %v after beta left, want [c1 x1]", got)
	}
	if k := th.h.subscriptions.KeeperOf("c1"); k != "w-alpha" {
		t.Fatalf("c1 keeper = %q after disconnect", k)
	}

	// A probe lease carries the subscription and takes no run slot.
	th.h.subscriptions.AssignKeepers(ctx)
	p, _ := th.st.GetSubscription(ctx, "c1")
	if p.ActiveSlots != 0 {
		t.Fatalf("keeping took a run slot: %d", p.ActiveSlots)
	}
}

// The hub's own machine is preferred as a new subscription's keeper; the lease it is
// sent opens the subscription's bundle.
func TestSubscriptionKeeperPrefersHubMachine(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.hostname = func() string { return "zulu" }
	alpha := th.connectWithAgents(t, "w-a", "alpha", "claude")
	zulu := th.connectWithAgents(t, "w-z", "zulu", "claude")
	// Empty sets first (each machine is told it keeps nothing).
	if got := expectKeep(t, alpha); len(got) != 0 {
		t.Fatalf("alpha keeps %v before any subscription", got)
	}
	if got := expectKeep(t, zulu); len(got) != 0 {
		t.Fatalf("zulu keeps %v before any subscription", got)
	}
	alpha.drain(protocol.MsgCredentialKeep, 200*time.Millisecond)
	zulu.drain(protocol.MsgCredentialKeep, 50*time.Millisecond)
	addSubscription(t, th.h, "c1", "claude", "Claude 1", time.Now().UTC())
	th.h.subscriptions.AssignKeepers(context.Background())
	k, err := protocol.DecodePayload[protocol.CredentialKeep](zulu.expect(protocol.MsgCredentialKeep, 3*time.Second))
	if err != nil || len(k.Leases) != 1 {
		t.Fatalf("zulu keep = %+v %v", k, err)
	}
	if l := k.Leases[0]; l.SubscriptionID != "c1" || l.SubscriptionName != "Claude 1" || l.Provider != "claude" || l.EnvVars["SYRE_TEST_ACCOUNT"] != "c1" {
		t.Fatalf("probe lease = %+v", l)
	}
	if got := alpha.drain(protocol.MsgCredentialKeep, 200*time.Millisecond); len(got) != 0 {
		t.Fatal("alpha was sent a set that did not change")
	}
}

// The fleet's accounts are one per subscription, whichever machines can run it: the
// keeper's report under the subscription's name, a placeholder until one is read, the first
// subscription of each agent as its default, an expired subscription signed out. A report for a
// subscription the machine doesn't keep is dropped.
func TestFleetAccountsOnePerSubscription(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.hostname = func() string { return "hub-host" }
	ctx := context.Background()
	t0 := time.Now().UTC()
	addSubscription(t, th.h, "c1", "claude", "Claude Work", t0)
	addSubscription(t, th.h, "c2", "claude", "Claude Home", t0.Add(time.Second))
	addSubscription(t, th.h, "x1", "codex", "Codex", t0)
	addSubscription(t, th.h, "g1", "grok", "Grok", t0)
	setSubscriptionStatus(t, th.st, "x1", protocol.SubscriptionStatusExpired, "token revoked")

	w1 := th.connectWithAgents(t, "w1", "alpha", "claude")
	w2 := th.connectWithAgents(t, "w2", "beta", "claude", "codex")
	keepers := waitKeepers(t, th.h, "c1", "c2", "x1")
	if keepers["c1"] != "w1" || keepers["c2"] != "w1" || keepers["x1"] != "w2" {
		t.Fatalf("keepers %v", keepers)
	}
	c1 := claudeAccount("c1", false)
	c1.Label, c1.Plan = "whatever the CLI calls it", "max"
	// w2 reports c1 too (it doesn't keep it) and x1 (it does).
	bogus := claudeAccount("c1", true)
	bogus.Plan = "bogus"
	x1 := protocol.AgentAccount{ID: "x1", Agent: "codex", ChatSupported: true, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	reportKept(t, th.h, w1, "w1", c1)
	w2.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: []protocol.AgentAccount{bogus, x1}})
	waitFor(t, 3*time.Second, "x1 stored", func() bool {
		recs, _ := th.st.ListAgentAccounts(ctx)
		return slices.ContainsFunc(recs, func(r store.AgentAccountRecord) bool { return r.AccountID == "x1" })
	})
	recs, _ := th.st.ListAgentAccounts(ctx)
	for _, r := range recs {
		if r.AccountID == "c1" && (r.WorkerID != "w1" || strings.Contains(r.JSON, "bogus")) {
			t.Fatalf("a non-keeper's report of c1 was stored: %+v", r)
		}
	}

	accts := th.h.subscriptions.FleetAccounts(ctx)
	byID := map[string]protocol.AgentAccount{}
	for _, a := range accts {
		if _, dup := byID[a.ID]; dup {
			t.Fatalf("%s listed twice", a.ID)
		}
		byID[a.ID] = a
	}
	if len(accts) != 4 {
		t.Fatalf("fleet accounts %d, want one per subscription (4): %+v", len(accts), accts)
	}
	if a := byID["c1"]; a.Label != "Claude Work" || a.Agent != "claude" || a.Plan != "max" || !a.IsDefault || a.Auth.State != protocol.AuthOK {
		t.Fatalf("c1 = %+v", a)
	}
	if a := byID["c2"]; a.IsDefault || a.Label != "Claude Home" || a.Auth.State != protocol.AuthUnknown || !strings.Contains(a.Auth.Detail, "Not checked yet") {
		t.Fatalf("c2 (never read) = %+v", a)
	}
	if a := byID["x1"]; !a.IsDefault || a.Auth.State != protocol.AuthLoggedOut || a.Auth.Detail != "token revoked" {
		t.Fatalf("x1 (expired) = %+v", a)
	}
	if a := byID["g1"]; !a.IsDefault || a.Auth.State != protocol.AuthUnknown || !strings.Contains(a.Auth.Detail, "Grok") {
		t.Fatalf("g1 (no machine has grok) = %+v", a)
	}

	// A machine runs every subscription whose CLI it has.
	var ids []string
	for _, a := range th.h.subscriptions.WorkerAccounts(ctx, "w1") {
		ids = append(ids, a.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"c1", "c2"}) {
		t.Fatalf("w1 accounts %v, want [c1 c2]", ids)
	}

	// Views carry the keeper.
	views, err := th.h.agentAccountViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		switch v.ID {
		case "c1":
			if v.WorkerID != "w1" || v.WorkerName != "alpha" || !v.WorkerOnline {
				t.Fatalf("c1 view %+v", v)
			}
		case "g1":
			if v.WorkerID != "" || v.WorkerOnline {
				t.Fatalf("g1 view %+v", v)
			}
		}
	}
}
