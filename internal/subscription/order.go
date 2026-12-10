package subscription

import (
	"cmp"
	"context"
	"slices"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// arrangedSetting is "1" once a person put the subscriptions in an order of their own
// (Reorder). Until then the hub keeps them ordered by use (OrderByUse).
const arrangedSetting = "agents_arranged"

// agentUse is the fleet's evidence of one agent's use: the distinct days it was used
// on any machine, and its sessions on all of them.
type agentUse struct {
	days     map[string]bool
	sessions int
}

// minUseDays is the fewest days of use that count as evidence. One day is as likely a
// sign-in or one of Syre's own checks of the agent as a person's choice of it.
const minUseDays = 2

// fleetUse joins the machines' evidence (protocol.MachineFacts.AgentUse) per agent. A
// day counts once however many machines saw it; machines that share a home folder
// count a session more than once, which only breaks ties. An agent used on fewer than
// minUseDays days has no evidence.
func fleetUse(machines [][]protocol.AgentUse) map[string]agentUse {
	out := map[string]agentUse{}
	for _, m := range machines {
		for _, u := range m {
			if u.Agent == "" || len(u.Days) == 0 {
				continue
			}
			e := out[u.Agent]
			if e.days == nil {
				e.days = map[string]bool{}
			}
			for _, d := range u.Days {
				e.days[d] = true
			}
			e.sessions += u.Sessions
			out[u.Agent] = e
		}
	}
	for agent, e := range out {
		if len(e.days) < minUseDays {
			delete(out, agent)
		}
	}
	return out
}

// compareAgents orders two agents for a fleet whose person has not arranged them: the
// one used on more days first, then the one with more sessions; an agent with no
// evidence comes after every agent with some, and agents without evidence (or tied)
// are in the order of how widely each is used (providers.PopularityRank), then by name.
func compareAgents(use map[string]agentUse, a, b string) int {
	ua, ub := use[a], use[b]
	return cmp.Or(
		cmp.Compare(len(ub.days), len(ua.days)),
		cmp.Compare(ub.sessions, ua.sessions),
		cmp.Compare(providers.PopularityRank(a), providers.PopularityRank(b)),
		cmp.Compare(a, b),
	)
}

// Arranged reports whether a person put the subscriptions in an order of their own.
func (s *Service) Arranged(ctx context.Context) bool {
	v, _, err := s.st.GetSetting(ctx, arrangedSetting)
	return err == nil && v == "1"
}

// use is the fleet's evidence of agent use, from every machine's last facts.
func (s *Service) use(ctx context.Context) map[string]agentUse {
	workers, err := s.st.ListWorkers(ctx)
	if err != nil {
		return nil
	}
	machines := make([][]protocol.AgentUse, 0, len(workers))
	for _, w := range workers {
		if f := protocol.DecodeMachineFacts(w.FactsJSON); f != nil {
			machines = append(machines, f.AgentUse)
		}
	}
	return fleetUse(machines)
}

// AgentOrder ranks agents for the fleet (compareAgents), and reports whether any of
// them has evidence of use behind its place.
func (s *Service) AgentOrder(ctx context.Context, agents []string) (ranked []string, byUse bool) {
	use := s.use(ctx)
	ranked = slices.Clone(agents)
	slices.SortFunc(ranked, func(a, b string) int { return compareAgents(use, a, b) })
	ranked = slices.Compact(ranked)
	for _, a := range ranked {
		byUse = byUse || len(use[a].days) > 0
	}
	return ranked, byUse
}

// OrderByUse puts the subscriptions in the order of their agents' use, unless a person
// arranged them: the agent used on the most days of the last month first, and agents
// with no record of use in the order of how widely each is used. Subscriptions of one
// agent keep the order they have. It runs when a subscription is added and when a
// machine reports its facts, and tells the browsers when the order changed.
func (s *Service) OrderByUse(ctx context.Context) {
	if s == nil || s.st == nil || s.Arranged(ctx) {
		return
	}
	subs, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil || len(subs) < 2 {
		return
	}
	use := s.use(ctx)
	sorted := slices.Clone(subs)
	slices.SortStableFunc(sorted, func(a, b store.Subscription) int {
		if a.Provider == b.Provider {
			return 0
		}
		return compareAgents(use, a.Provider, b.Provider)
	})
	ids := make([]string, len(sorted))
	same := true
	for i, p := range sorted {
		ids[i] = p.ID
		same = same && p.ID == subs[i].ID
	}
	if same {
		return
	}
	if err := s.st.ReorderSubscriptions(ctx, ids); err != nil {
		// A subscription added or removed meanwhile: the next run orders them.
		return
	}
	s.BroadcastChanged(ctx)
}
