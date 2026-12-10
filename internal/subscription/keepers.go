package subscription

// Subscriptions are the only agent accounts (SYR-2Q6YJ). Each one is usable on every
// machine that has its CLI installed. Its login state, plan, usage windows and models
// are read by exactly one connected machine, its keeper: the hub hands each machine the
// subscriptions it keeps (credential.keep, with a probe lease), and the machine probes
// them on its usage schedule and reports them in agent.capabilities. So the fleet has
// one entry per subscription, with one set of numbers, however many machines can run it.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// keepers is which connected machine keeps each subscription, and what each machine
// was last sent.
type keepers struct {
	// run serializes assignments.
	run sync.Mutex

	mu             sync.Mutex
	bySubscription map[string]string // subscription id -> worker id
	sent           map[string]string // worker id -> signature of the last credential.keep
}

// keeperOf returns the machine keeping subscriptionID ("" when none is connected).
func (k *keepers) keeperOf(subscriptionID string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.bySubscription[subscriptionID]
}

// forget drops what workerID was sent, so its next connection gets its set again.
func (k *keepers) forget(workerID string) {
	k.mu.Lock()
	delete(k.sent, workerID)
	k.mu.Unlock()
}

// KeeperOf returns the machine keeping subscriptionID ("" when none is connected).
func (s *Service) KeeperOf(subscriptionID string) string { return s.keepers.keeperOf(subscriptionID) }

// ForgetKeeper drops what machine was sent, so its next connection gets its set again.
func (s *Service) ForgetKeeper(machine string) { s.keepers.forget(machine) }

// AssignKeepersSoon re-assigns keepers off the caller's path.
func (s *Service) AssignKeepersSoon() {
	s.background.Go(func(ctx context.Context) { s.AssignKeepers(ctx) })
}

// AssignKeepers picks a keeper for every subscription that isn't disabled (its current
// keeper while that stays connected with the CLI; else the hub's own machine, then the
// first by name), sends every connected machine whose set changed its full set, and tells
// browsers when a keeper changed.
func (s *Service) AssignKeepers(ctx context.Context) {
	if s == nil || s.st == nil || s.secretBox() == nil {
		return
	}
	s.keepers.run.Lock()
	defer s.keepers.run.Unlock()

	subs, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return
	}
	workers, err := s.st.ListWorkers(ctx)
	if err != nil {
		return
	}
	var online []store.Worker
	for _, w := range workers {
		if s.links.Linked(w.ID) {
			online = append(online, w)
		}
	}
	s.sortByKeeperPreference(online)

	s.keepers.mu.Lock()
	prev := s.keepers.bySubscription
	s.keepers.mu.Unlock()

	plan := s.planKeepers(subs, online, prev)

	s.keepers.mu.Lock()
	s.keepers.bySubscription = plan.next
	if s.keepers.sent == nil {
		s.keepers.sent = map[string]string{}
	}
	var sends []string
	for _, w := range online {
		sigs := plan.sigs[w.ID]
		slices.Sort(sigs)
		sig := strings.Join(sigs, "\x01")
		if prevSig, ok := s.keepers.sent[w.ID]; ok && prevSig == sig {
			continue
		}
		s.keepers.sent[w.ID] = sig
		sends = append(sends, w.ID)
	}
	s.keepers.mu.Unlock()

	for _, wid := range sends {
		l := plan.leases[wid]
		if l == nil {
			l = []protocol.CredentialLease{}
		}
		_ = s.links.Send(wid, protocol.MsgCredentialKeep, protocol.CredentialKeep{Leases: l}) // a machine that left gets its set when it links again
	}
	// Browsers show each subscription's keeper and whether one is connected.
	if !maps.Equal(prev, plan.next) {
		s.onAccounts(ctx)
	}
}

// keeperPlan is an assignment of keepers: each subscription's keeper, and each keeper's
// probe leases and the signatures of what they hold.
type keeperPlan struct {
	next   map[string]string
	leases map[string][]protocol.CredentialLease
	sigs   map[string][]string
}

// planKeepers assigns each subscription that isn't disabled to a machine of online
// (ordered by keeper preference) that has its CLI: its keeper in prev while that
// stays a candidate, else the first.
func (s *Service) planKeepers(subs []store.Subscription, online []store.Worker, prev map[string]string) keeperPlan {
	plan := keeperPlan{next: map[string]string{}, leases: map[string][]protocol.CredentialLease{}, sigs: map[string][]string{}}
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
		lease, err := s.probeLease(p)
		if err != nil {
			s.logger.Warn("subscription cannot be kept", "subscription", p.Name, "err", err)
			continue
		}
		plan.next[p.ID] = keeper
		plan.leases[keeper] = append(plan.leases[keeper], lease)
		sum := sha256.Sum256([]byte(p.EncryptedPayload))
		plan.sigs[keeper] = append(plan.sigs[keeper], p.ID+"\x00"+p.Name+"\x00"+p.Provider+"\x00"+hex.EncodeToString(sum[:8]))
	}
	return plan
}

// sortByKeeperPreference orders machines for keeping subscriptions: the hub's own
// machine first, then by name.
func (s *Service) sortByKeeperPreference(workers []store.Worker) {
	isHub := s.machines.HubMachine()
	slices.SortFunc(workers, func(a, b store.Worker) int {
		if la, lb := isHub(a), isHub(b); la != lb {
			if la {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
}

// probeLease is the lease a keeper probes a subscription with. It takes no run slot.
func (s *Service) probeLease(p store.Subscription) (protocol.CredentialLease, error) {
	bundle, err := s.OpenCredentialBundle(p)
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

// decodeAccount reads a keeper's stored reading of an account.
func decodeAccount(rec store.AgentAccountRecord) (protocol.AgentAccount, bool) {
	var a protocol.AgentAccount
	if err := json.Unmarshal([]byte(rec.JSON), &a); err != nil {
		return a, false
	}
	if a.ID == "" {
		a.ID = rec.AccountID
	}
	return a, true
}

// FleetAccounts lists every subscription as an account: its keeper's last report,
// under the subscription's own name, or (never probed yet) its login state unknown. An
// expired subscription reads as signed out. They are in the person's order
// (store.Subscription.Position), the first subscription of each agent is its default,
// and a subscription's own default model and effort are its account's.
func (s *Service) FleetAccounts(ctx context.Context) []protocol.AgentAccount {
	subs, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return nil
	}
	probed := map[string]protocol.AgentAccount{}
	if recs, err := s.st.ListAgentAccounts(ctx); err == nil {
		for _, r := range recs {
			if a, ok := decodeAccount(r); ok {
				probed[r.AccountID] = a
			}
		}
	}
	seenAgent := map[string]bool{}
	out := make([]protocol.AgentAccount, 0, len(subs))
	for _, p := range subs {
		a, ok := probed[p.ID]
		if !ok {
			a = protocol.AgentAccount{
				Auth:          protocol.AgentAuthStatus{State: protocol.AuthUnknown, Detail: "Not checked yet: no machine with " + AgentName(p.Provider) + " installed has read it."},
				ChatSupported: true,
			}
		}
		a.ID, a.Agent, a.Label = p.ID, p.Provider, p.Name
		a.IsDefault = !seenAgent[p.Provider]
		seenAgent[p.Provider] = true
		applySubscriptionAuth(&a, p)
		applySubscriptionDefaults(&a, p)
		out = append(out, a)
	}
	return out
}

// applySubscriptionDefaults makes the subscription's own default model and effort the
// account's, when the account's CLI has them (a model the CLI no longer lists, or an
// effort the model does not take, leaves the agent's own default).
func applySubscriptionDefaults(a *protocol.AgentAccount, p store.Subscription) {
	if p.DefaultModel == "" {
		return
	}
	at := slices.IndexFunc(a.Models, func(m protocol.AgentModel) bool { return m.ID == p.DefaultModel })
	if at < 0 {
		return
	}
	a.DefaultModel = p.DefaultModel
	// The list is the keeper's report, shared with every reader: change a copy.
	a.Models = slices.Clone(a.Models)
	for i := range a.Models {
		a.Models[i].IsDefault = i == at
	}
	if p.DefaultEffort != "" && slices.ContainsFunc(a.Models[at].Efforts, func(e protocol.AgentEffort) bool { return e.ID == p.DefaultEffort }) {
		a.Models[at].DefaultEffort = p.DefaultEffort
	}
}

// applySubscriptionAuth overlays what the subscription itself knows of its sign-in on
// a keeper's reading: expired reads as signed out, and a non-refreshable sign-in that
// ends within a day as expiring.
func applySubscriptionAuth(a *protocol.AgentAccount, p store.Subscription) {
	if p.Status == protocol.SubscriptionStatusExpired {
		a.Auth.State = protocol.AuthLoggedOut
		a.Auth.Detail = cmp.Or(p.CooldownReason, "The subscription's sign-in expired.")
		return
	}
	if p.ExpiresAt == nil {
		return
	}
	if a.Auth.ExpiresAt == nil {
		exp := p.ExpiresAt.UTC()
		a.Auth.ExpiresAt = &exp
	}
	if a.Auth.State == protocol.AuthOK && !p.RefreshSupported && time.Until(*p.ExpiresAt) < 24*time.Hour {
		a.Auth.State = protocol.AuthExpiring
		a.Auth.Detail = "Sign-in expires soon; reconnect to avoid interrupting sessions."
	}
}

// AgentName is an agent's CLI as people know it, for messages.
func AgentName(agent string) string {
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

// WorkerAccounts returns the subscriptions a machine can run: every one whose CLI it
// has installed. Whether one runs as an agent chat there is the machine's own fact (its
// worker.hello chat_agents), not the reading of whichever machine keeps the subscription.
func (s *Service) WorkerAccounts(ctx context.Context, workerID string) []protocol.AgentAccount {
	w, err := s.st.GetWorker(ctx, workerID)
	if err != nil {
		return nil
	}
	chatAgents := s.machines.ChatAgents(workerID)
	var out []protocol.AgentAccount
	for _, a := range s.FleetAccounts(ctx) {
		if slices.Contains(w.Agents, a.Agent) {
			a.ChatSupported = chatAgents[a.Agent]
			out = append(out, a)
		}
	}
	return out
}

// loginMachineFor picks the connected machine a sign-in for agent runs on: of those
// with the CLI installed, the first in keeper order.
func (s *Service) loginMachineFor(ctx context.Context, agent string) string {
	workers, err := s.st.ListWorkers(ctx)
	if err != nil {
		return ""
	}
	s.sortByKeeperPreference(workers)
	for _, w := range workers {
		if slices.Contains(w.Agents, agent) && s.links.Linked(w.ID) {
			return w.ID
		}
	}
	return ""
}

// MockSubscriptions are the mock engine's two scripted subscriptions (e2e): "mock2" is
// never exhausted.
var MockSubscriptions = []struct{ ID, Name string }{{"mock", "Mock"}, {"mock2", "Mock 2"}}

// EnsureMockSubscriptions adds the mock engine's subscriptions once a machine runs the
// mock engine (syred --enable-mock-driver).
func (s *Service) EnsureMockSubscriptions(ctx context.Context, agents []string) {
	if s.secretBox() == nil || !slices.Contains(agents, "mock") {
		return
	}
	created := false
	for _, m := range MockSubscriptions {
		if _, err := s.st.GetSubscription(ctx, m.ID); err == nil {
			continue
		}
		sealed, err := s.SealCredentialBundle(m.ID, &protocol.CredentialBundle{EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": m.ID}})
		if err != nil {
			return
		}
		if _, err := s.st.CreateSubscription(ctx, store.Subscription{
			ID: m.ID, Name: m.Name, Provider: "mock", AuthType: protocol.SubscriptionAuthAPIKey,
			EncryptedPayload: sealed, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 64,
		}); err == nil {
			created = true
		}
	}
	if created {
		s.BroadcastChanged(ctx)
	}
}

// OnUsageObserved passes usage a chat or run saw on machine from to the machine keeping
// that subscription, which takes it as a rider: its own poll moves out and the
// subscription's numbers stay current.
func (s *Service) OnUsageObserved(from string, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.AgentUsageShared](env)
	if err != nil || p.AccountID == "" || len(p.Usage) == 0 {
		return
	}
	keeper := s.keepers.keeperOf(p.AccountID)
	if keeper == "" || keeper == from {
		return
	}
	p.FromWorker = from
	_ = s.links.Send(keeper, protocol.MsgAgentUsageShared, p) // a rider: the keeper polls on its own anyway
}
