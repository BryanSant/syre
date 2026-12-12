package subscription

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	workerlogin "github.com/BryanSant/syre/internal/worker/login"
)

// The roster is the person's arrangement of the fleet's agents: the order work uses the
// subscriptions in, the subscription the Orchestrator runs on, and the agents that are
// installed but set aside.
const (
	// orchestratorSetting holds the id of the subscription the Orchestrator runs on.
	orchestratorSetting = "orchestrator_subscription_id"
	// inactiveAgentsSetting holds the agents a person set aside, as a JSON list.
	inactiveAgentsSetting = "inactive_agents"
)

// Reorder puts the subscriptions in the order of ids (every one, once) and tells the
// browsers: new work uses the first that can take it. The order is the person's from
// then on: the hub no longer orders them by use (OrderByUse).
func (s *Service) Reorder(ctx context.Context, ids []string) error {
	if err := s.st.ReorderSubscriptions(ctx, ids); err != nil {
		return err
	}
	if err := s.st.SetSettings(ctx, map[string]string{arrangedSetting: "1"}); err != nil {
		return err
	}
	s.BroadcastChanged(ctx)
	return nil
}

// OrchestratorSubscription is the id of the subscription the Orchestrator runs on, ""
// when none is named (or the one named is gone).
func (s *Service) OrchestratorSubscription(ctx context.Context) string {
	id, _, err := s.st.GetSetting(ctx, orchestratorSetting)
	if err != nil || id == "" {
		return ""
	}
	if _, err := s.st.GetSubscription(ctx, id); err != nil {
		return ""
	}
	return id
}

// SetOrchestrator names subscription id as the one the Orchestrator runs on ("" names
// none) and tells the browsers. There is one setting, so at most one has it.
func (s *Service) SetOrchestrator(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id != "" {
		p, err := s.st.GetSubscription(ctx, id)
		if err != nil {
			return err
		}
		id = p.ID
	}
	if err := s.st.SetSettings(ctx, map[string]string{orchestratorSetting: id}); err != nil {
		return err
	}
	s.BroadcastChanged(ctx)
	s.orchestratorChanged(ctx)
	return nil
}

// InactiveAgents lists the agents a person set aside, sorted: installed agents with no
// subscription that are no longer offered (the footer leaves them out).
func (s *Service) InactiveAgents(ctx context.Context) []string {
	raw, _, err := s.st.GetSetting(ctx, inactiveAgentsSetting)
	if err != nil || raw == "" {
		return []string{}
	}
	var agents []string
	if json.Unmarshal([]byte(raw), &agents) != nil {
		return []string{}
	}
	return agents
}

// Roster is the arrangement of the fleet's agents as a page shows it.
type Roster struct {
	// Inactive are the agents a person set aside, sorted.
	Inactive []string `json:"inactive"`
	// Order ranks every agent Syre runs, first to last: by the person's recent use where
	// the machines hold a record of it, then by how widely each is used (AgentOrder).
	Order []string `json:"order"`
	// ByUse: evidence of use decided at least one place in Order.
	ByUse bool `json:"by_use"`
	// Arranged: a person put the subscriptions in an order of their own, which the hub
	// then leaves alone.
	Arranged bool `json:"arranged"`
	// LoginFlows names, for every agent Syre runs, the kinds of browser sign-in its
	// built-in login flows can take (workerlogin.FlowKinds; empty when it has none), so the
	// sign-in dialog knows the steps it may show before the login starts.
	LoginFlows map[string][]protocol.LoginFlowKind `json:"login_flows"`
}

// Roster reads the arrangement of the fleet's agents.
func (s *Service) Roster(ctx context.Context) Roster {
	order, byUse := s.AgentOrder(ctx, providers.All())
	return Roster{
		Inactive:   s.InactiveAgents(ctx),
		Order:      order,
		ByUse:      byUse,
		Arranged:   s.Arranged(ctx),
		LoginFlows: loginFlows(),
	}
}

// loginFlows is Roster.LoginFlows: every agent's candidate sign-in kinds.
func loginFlows() map[string][]protocol.LoginFlowKind {
	all := providers.All()
	out := make(map[string][]protocol.LoginFlowKind, len(all))
	for _, agent := range all {
		out[agent] = workerlogin.FlowKinds(agent)
	}
	return out
}

// SetAgentActive sets agent aside (active false) or offers it again, and tells the
// browsers.
func (s *Service) SetAgentActive(ctx context.Context, agent string, active bool) ([]string, error) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if !isValidProvider(agent) {
		return nil, invalid("unknown agent: " + agent)
	}
	agents := slices.DeleteFunc(s.InactiveAgents(ctx), func(a string) bool { return a == agent })
	if !active {
		agents = append(agents, agent)
		slices.Sort(agents)
	}
	raw, err := json.Marshal(agents)
	if err != nil {
		return nil, err
	}
	if err := s.st.SetSettings(ctx, map[string]string{inactiveAgentsSetting: string(raw)}); err != nil {
		return nil, err
	}
	s.BroadcastChanged(ctx)
	return agents, nil
}

// metas is subs as browsers see them, the Orchestrator's marked.
func (s *Service) metas(ctx context.Context, subs []store.Subscription) []protocol.SubscriptionMeta {
	crowned := s.OrchestratorSubscription(ctx)
	out := make([]protocol.SubscriptionMeta, 0, len(subs))
	for _, p := range subs {
		m := toMeta(p)
		m.Orchestrator = crowned != "" && p.ID == crowned
		out = append(out, m)
	}
	return out
}

// meta is p as browsers see it.
func (s *Service) meta(ctx context.Context, p store.Subscription) protocol.SubscriptionMeta {
	return s.metas(ctx, []store.Subscription{p})[0]
}

// orchestratorChanged tells the hub the Orchestrator's subscription or its defaults
// changed.
func (s *Service) orchestratorChanged(ctx context.Context) {
	if s.onCrown != nil {
		s.onCrown(ctx)
	}
}
