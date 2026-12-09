package controller

// Subscriptions are the only agent accounts (SYR-2Q6YJ). Each one is usable on every machine that has its CLI installed. Its login
// state, plan, usage windows and models are read by exactly one connected machine, its
// keeper: the hub hands each machine the subscriptions it keeps (credential.keep, with a probe
// lease), and the machine probes them on its usage schedule and reports them in
// agent.capabilities. So the fleet has one entry per subscription, with one set of
// numbers, however many machines can run it.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// subscriptionKeepers is which connected machine keeps each subscription, and what each
// machine was last sent.
type subscriptionKeepers struct {
	// run serializes assignments.
	run sync.Mutex

	mu             sync.Mutex
	bySubscription map[string]string // subscription id -> worker id
	sent           map[string]string // worker id -> signature of the last credential.keep
}

// keeperOf returns the machine keeping subscriptionID ("" when none is connected).
func (k *subscriptionKeepers) keeperOf(subscriptionID string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.bySubscription[subscriptionID]
}

// forget drops what workerID was sent, so its next connection gets its set again.
func (k *subscriptionKeepers) forget(workerID string) {
	k.mu.Lock()
	delete(k.sent, workerID)
	k.mu.Unlock()
}

// assignKeepersSoon re-assigns keepers off the caller's path.
func (h *Hub) assignKeepersSoon() {
	h.goBackground(func(ctx context.Context) { h.assignKeepers(ctx) })
}

// assignKeepers picks a keeper for every subscription that isn't disabled (its current
// keeper while that stays connected with the CLI; else the hub's own machine, then the
// first by name), sends every connected machine whose set changed its full set, and tells
// browsers when a keeper changed.
func (h *Hub) assignKeepers(ctx context.Context) {
	if h == nil || h.store == nil || h.secretBox == nil {
		return
	}
	h.keepers.run.Lock()
	defer h.keepers.run.Unlock()

	subs, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return
	}
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return
	}
	var online []store.Worker
	for _, w := range workers {
		if h.IsWorkerConnected(w.ID) {
			online = append(online, w)
		}
	}
	h.sortByKeeperPreference(online)

	h.keepers.mu.Lock()
	prev := h.keepers.bySubscription
	h.keepers.mu.Unlock()

	next := map[string]string{}
	leases := map[string][]protocol.CredentialLease{}
	sigs := map[string][]string{}
	for _, p := range subs {
		if p.Status == protocol.SubscriptionStatusDisabled {
			continue
		}
		var cands []string
		for _, w := range online {
			if slices.Contains(w.Agents, p.Provider) {
				cands = append(cands, w.ID)
			}
		}
		if len(cands) == 0 {
			continue
		}
		keeper := cands[0]
		if cur := prev[p.ID]; slices.Contains(cands, cur) {
			keeper = cur
		}
		lease, err := h.probeLease(p)
		if err != nil {
			h.logger.Warn("subscription cannot be kept", "subscription", p.Name, "err", err)
			continue
		}
		next[p.ID] = keeper
		leases[keeper] = append(leases[keeper], lease)
		sum := sha256.Sum256([]byte(p.EncryptedPayload))
		sigs[keeper] = append(sigs[keeper], p.ID+"\x00"+p.Name+"\x00"+p.Provider+"\x00"+hex.EncodeToString(sum[:8]))
	}

	h.keepers.mu.Lock()
	h.keepers.bySubscription = next
	if h.keepers.sent == nil {
		h.keepers.sent = map[string]string{}
	}
	var sends []string
	for _, w := range online {
		s := sigs[w.ID]
		slices.Sort(s)
		sig := strings.Join(s, "\x01")
		if prevSig, ok := h.keepers.sent[w.ID]; ok && prevSig == sig {
			continue
		}
		h.keepers.sent[w.ID] = sig
		sends = append(sends, w.ID)
	}
	h.keepers.mu.Unlock()

	for _, wid := range sends {
		l := leases[wid]
		if l == nil {
			l = []protocol.CredentialLease{}
		}
		h.sendWorkerJSONTo(wid, protocol.MsgCredentialKeep, protocol.CredentialKeep{Leases: l})
	}
	// Browsers show each subscription's keeper and whether one is connected.
	if !maps.Equal(prev, next) {
		h.broadcastAccounts(ctx)
	}
}

// sortByKeeperPreference orders machines for keeping subscriptions: the hub's own
// machine first, then by name.
func (h *Hub) sortByKeeperPreference(workers []store.Worker) {
	host := ""
	if h.hostname != nil {
		host = h.hostname()
	}
	slices.SortFunc(workers, func(a, b store.Worker) int {
		if la, lb := isLocalhostWorker(a, host), isLocalhostWorker(b, host); la != lb {
			if la {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
}

// probeLease is the lease a keeper probes a subscription with. It takes no run slot.
func (h *Hub) probeLease(p store.Subscription) (protocol.CredentialLease, error) {
	bundle, err := h.OpenCredentialBundle(p)
	if err != nil {
		return protocol.CredentialLease{}, err
	}
	if prov, ok := providers.Get(p.Provider); ok && p.RefreshSupported {
		bundle = prov.StripForLease(bundle)
	}
	return protocol.CredentialLease{
		SubscriptionID: p.ID, SubscriptionName: p.Name, Provider: p.Provider,
		Files: bundle.Files, EnvVars: bundle.EnvVars,
	}, nil
}

// fleetAccounts lists every subscription as an account: its keeper's last
// report, under the subscription's own name, or (never probed yet) its login state unknown.
// An expired subscription reads as signed out; the first subscription of each agent is its default.
func (h *Hub) fleetAccounts(ctx context.Context) []protocol.AgentAccount {
	subs, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return nil
	}
	probed := map[string]protocol.AgentAccount{}
	if recs, err := h.store.ListAgentAccounts(ctx); err == nil {
		for _, r := range recs {
			if a, ok := decodeAccount(r); ok {
				probed[r.AccountID] = a
			}
		}
	}
	slices.SortStableFunc(subs, func(a, b store.Subscription) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Name, b.Name))
	})
	seenAgent := map[string]bool{}
	out := make([]protocol.AgentAccount, 0, len(subs))
	for _, p := range subs {
		a, ok := probed[p.ID]
		if !ok {
			a = protocol.AgentAccount{
				Auth:          protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "Not checked yet: no machine with " + providerAgentName(p.Provider) + " installed has read it."},
				ChatSupported: true,
			}
		}
		a.ID, a.Agent, a.Label = p.ID, p.Provider, p.Name
		a.IsDefault = !seenAgent[p.Provider]
		seenAgent[p.Provider] = true
		if p.Status == protocol.SubscriptionStatusExpired {
			a.Auth.State = protocol.AuthLoggedOut
			a.Auth.Detail = cmp.Or(p.CooldownReason, "The subscription's sign-in expired.")
		} else if p.ExpiresAt != nil {
			if a.Auth.ExpiresAt == nil {
				exp := p.ExpiresAt.UTC()
				a.Auth.ExpiresAt = &exp
			}
			if a.Auth.State == protocol.AuthOK && !p.RefreshSupported && time.Until(*p.ExpiresAt) < 24*time.Hour {
				a.Auth.State = protocol.AuthExpiring
				a.Auth.Detail = "Sign-in expires soon; reconnect to avoid interrupting sessions."
			}
		}
		out = append(out, a)
	}
	return out
}

// providerAgentName is an agent's CLI as people know it, for messages.
func providerAgentName(agent string) string {
	switch agent {
	case "agy":
		return "Antigravity"
	case "copilot":
		return "Copilot"
	case "codex":
		return "Codex"
	case "grok":
		return "Grok"
	case "muse":
		return "Muse"
	case "opencode":
		return "OpenCode"
	case "kiro":
		return "Kiro"
	case "pi":
		return "Pi"
	case "claude":
		return "Claude Code"
	case "mock":
		return "the mock agent"
	}
	return agent
}

// workerAccounts returns the subscriptions a machine can run: every one whose CLI it has
// installed. Whether one runs as an agent chat there is the machine's own fact (its
// worker.hello chat_agents, as runsAsChat reads it), not the reading of whichever machine
// keeps the subscription.
func (h *Hub) workerAccounts(ctx context.Context, workerID string) []protocol.AgentAccount {
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return nil
	}
	h.mu.RLock()
	var chatAgents map[string]bool
	if wc := h.workers[workerID]; wc != nil {
		chatAgents = wc.chatAgents
	}
	h.mu.RUnlock()
	var out []protocol.AgentAccount
	for _, a := range h.fleetAccounts(ctx) {
		if slices.Contains(w.Agents, a.Agent) {
			a.ChatSupported = chatAgents[a.Agent]
			out = append(out, a)
		}
	}
	return out
}

// loginWorkerFor picks the connected machine a sign-in for agent runs on: of those with
// the CLI installed, the first in keeper order.
func (h *Hub) loginWorkerFor(ctx context.Context, agent string) *workerConn {
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return nil
	}
	h.sortByKeeperPreference(workers)
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, w := range workers {
		if wc := h.workers[w.ID]; wc != nil && slices.Contains(w.Agents, agent) {
			return wc
		}
	}
	return nil
}

// mockSubscriptions are the mock engine's two scripted subscriptions (e2e): "mock2" is
// never exhausted.
var mockSubscriptions = []struct{ id, name string }{{"mock", "Mock"}, {"mock2", "Mock 2"}}

// ensureMockSubscriptions adds the mock engine's subscriptions once a machine
// runs the mock engine (syred --enable-mock-driver).
func (h *Hub) ensureMockSubscriptions(ctx context.Context, agents []string) {
	if h.secretBox == nil || !slices.Contains(agents, "mock") {
		return
	}
	created := false
	for _, m := range mockSubscriptions {
		if _, err := h.store.GetSubscription(ctx, m.id); err == nil {
			continue
		}
		sealed, err := h.SealCredentialBundle(m.id, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": m.id}})
		if err != nil {
			return
		}
		if _, err := h.store.CreateSubscription(ctx, store.Subscription{
			ID: m.id, Name: m.name, Provider: "mock", AuthType: protocol.SubscriptionAuthAPIKey,
			EncryptedPayload: sealed, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 64,
		}); err == nil {
			created = true
		}
	}
	if created {
		h.broadcastSubscriptionsChanged(ctx)
	}
}
