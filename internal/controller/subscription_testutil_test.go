package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

// addSubscription puts subscription id (agent provider, shown as name) to the hub.
func addSubscription(t testing.TB, h *Hub, id, provider, name string, createdAt time.Time) store.Subscription {
	t.Helper()
	sealed, err := h.subscriptions.SealCredentialBundle(id, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_TEST_ACCOUNT": id}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := h.store.CreateSubscription(context.Background(), store.Subscription{
		ID: id, Name: name, Provider: provider, AuthType: protocol.SubscriptionAuthAPIKey,
		EncryptedPayload: sealed, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 64, CreatedAt: createdAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// addAccountSubscriptions adds each account not already a subscription, under its label:
// the accounts marked default first, so each is its agent's first (default) subscription.
func addAccountSubscriptions(t testing.TB, h *Hub, accts ...protocol.AgentAccount) {
	t.Helper()
	ordered := slices.Clone(accts)
	slices.SortStableFunc(ordered, func(a, b protocol.AgentAccount) int {
		if a.IsDefault != b.IsDefault {
			if a.IsDefault {
				return -1
			}
			return 1
		}
		return 0
	})
	base := time.Now().UTC()
	for i, a := range ordered {
		if _, err := h.store.GetSubscription(context.Background(), a.ID); err == nil {
			continue
		}
		addSubscription(t, h, a.ID, a.Agent, cmp.Or(a.Label, a.ID), base.Add(time.Duration(i)*time.Millisecond))
	}
}

// accountAgents is the agents of accts, in order, once each.
func accountAgents(accts []protocol.AgentAccount) []string {
	var out []string
	for _, a := range accts {
		if !slices.Contains(out, a.Agent) {
			out = append(out, a.Agent)
		}
	}
	return out
}

// waitKeepers waits until every one of ids has a keeper, and returns them.
func waitKeepers(t testing.TB, h *Hub, ids ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		all := true
		for _, id := range ids {
			out[id] = h.subscriptions.KeeperOf(id)
			if out[id] == "" {
				all = false
			}
		}
		if all {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for keepers of %v: %v", ids, out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// provideSubscriptions readies the subscriptions for a fake worker with agents installed, as a
// real fleet is: each agent CLI without a subscription gets one (the mock engine its two,
// as the hub seeds them), and every subscription of those agents that no machine has
// read yet gets a reading: signed in, and (unless th.chatAccounts) without structured
// chat, so orchestrator work on it runs as a plain task (task.start), as these tests
// expect. A test that wants particular accounts adds or reports them itself.
func (th *testHub) provideSubscriptions(t *testing.T, workerID string, agents []string) {
	t.Helper()
	if th.h.secretBox == nil {
		return
	}
	ctx := context.Background()
	for _, agent := range agents {
		if agent == "shell" {
			continue
		}
		if _, ok := providers.Get(agent); !ok {
			continue
		}
		if ps, err := th.st.ListSubscriptions(ctx, store.SubscriptionFilter{Provider: agent}); err != nil || len(ps) > 0 {
			continue
		}
		if agent == "mock" {
			for _, m := range subscription.MockSubscriptions {
				sealed, err := th.h.subscriptions.SealCredentialBundle(m.ID, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": m.ID}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := th.st.CreateSubscription(ctx, store.Subscription{
					ID: m.ID, Name: m.Name, Provider: "mock", AuthType: protocol.SubscriptionAuthAPIKey,
					EncryptedPayload: sealed, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 64,
				}); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		if _, err := th.st.GetSubscription(ctx, agent); err == nil {
			continue
		}
		addSubscription(t, th.h, agent, agent, "Test "+subscription.AgentName(agent), time.Now().UTC())
	}
	subs, err := th.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	if recs, err := th.st.ListAgentAccounts(ctx); err == nil {
		for _, r := range recs {
			read[r.AccountID] = true
		}
	}
	for _, p := range subs {
		if !read[p.ID] && slices.Contains(agents, p.Provider) {
			th.putReading(t, workerID, p, th.chatAccounts)
		}
	}
}

// putReading stores a reading of subscription p by workerID: signed in, chat as given.
func (th *testHub) putReading(t *testing.T, workerID string, p store.Subscription, chat bool) {
	t.Helper()
	a := protocol.AgentAccount{ID: p.ID, Agent: p.Provider, Label: p.Name, ChatSupported: chat, Auth: protocol.AgentAuthStatus{State: protocol.AuthOK}}
	raw, err := json.Marshal(a, protocol.JSONOptions)
	if err != nil {
		t.Fatal(err)
	}
	if err := th.st.UpsertAgentAccount(context.Background(), store.AgentAccountRecord{WorkerID: workerID, AccountID: p.ID, JSON: string(raw), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// markChatCapable makes every subscription of agents (default: the mock engine's) read
// as signed in with structured chat, and every fake worker that has those agents run
// them as agent chats, now and for workers connected after, for tests whose work runs as
// agent chats (issue runs).
func (th *testHub) markChatCapable(t *testing.T, agents ...string) {
	t.Helper()
	if len(agents) == 0 {
		agents = []string{"mock"}
	}
	th.chatAccounts = true
	th.chatAgents = append(th.chatAgents, agents...)
	if workers, err := th.st.ListWorkers(context.Background()); err == nil {
		th.h.mu.Lock()
		for _, w := range workers {
			wc := th.h.workers[w.ID]
			if wc == nil {
				continue
			}
			chat := maps.Clone(wc.chatAgents)
			if chat == nil {
				chat = map[string]bool{}
			}
			for _, a := range agents {
				if slices.Contains(w.Agents, a) {
					chat[a] = true
				}
			}
			wc.chatAgents = chat
		}
		th.h.mu.Unlock()
	}
	subs, err := th.st.ListSubscriptions(context.Background(), store.SubscriptionFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range subs {
		if slices.Contains(agents, p.Provider) {
			th.putReading(t, th.h.subscriptions.KeeperOf(p.ID), p, true)
		}
	}
}

// reportKept sends fw's capability report of the accounts among accts it keeps, and
// waits until the hub has stored them.
func reportKept(t *testing.T, h *Hub, fw *fakeWorker, workerID string, accts ...protocol.AgentAccount) {
	t.Helper()
	var ids []string
	for _, a := range accts {
		ids = append(ids, a.ID)
	}
	keepers := waitKeepers(t, h, ids...)
	var mine []protocol.AgentAccount
	for _, a := range accts {
		if keepers[a.ID] == workerID {
			mine = append(mine, a)
		}
	}
	if len(mine) == 0 {
		return
	}
	since := time.Now().UTC().Add(-time.Millisecond)
	fw.send(protocol.MsgAgentCapabilities, protocol.AgentCapabilitiesReport{Accounts: mine})
	waitFor(t, 3*time.Second, "kept accounts stored", func() bool {
		recs, _ := h.store.ListAgentAccounts(context.Background())
		n := 0
		for _, r := range recs {
			if r.WorkerID == workerID && !r.UpdatedAt.Before(since) && slices.ContainsFunc(mine, func(a protocol.AgentAccount) bool { return a.ID == r.AccountID }) {
				n++
			}
		}
		return n == len(mine)
	})
}
