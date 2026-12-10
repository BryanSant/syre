package routing

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// ProviderIndex is the active provider.disable set plus the accounts workers
// have reported. An exhausted usage window with a future resets_at is included
// as an account disable so placement skips it as soon as the report is stored.
type ProviderIndex struct {
	// Now is the clock the index was built at (zero: the time it is asked).
	Now time.Time
	// Agents and Accounts are the provider.disable directives in force, keyed by
	// lowercase agent name and by account id.
	Agents   map[string]store.Directive
	Accounts map[string]store.Directive
	// Reported are the accounts the machines have reported, and Subscriptions the
	// fleet's subscriptions.
	Reported      []protocol.AgentAccount
	Subscriptions []store.Subscription
}

// PreferDirective keeps the tightest disable. An open-ended until hides the
// clock. A fallback on either row is kept. A zero cur means next is the first row.
func PreferDirective(cur, next store.Directive) store.Directive {
	if cur.Kind == "" {
		return next
	}
	out := cur
	if out.Params.Fallback == "" {
		out.Params.Fallback = next.Params.Fallback
	}
	switch {
	case out.Until == nil || next.Until == nil:
		out.Until = nil
	case next.Until.Before(*out.Until):
		out.Until = next.Until
	}
	return out
}

// AccountDisabled reports a provider.disable in force on account id.
func (idx ProviderIndex) AccountDisabled(id string) bool {
	if id == "" {
		return false
	}
	_, ok := idx.Accounts[id]
	return ok
}

// AgentBlocked reports an agent-wide directive, or that every reported account
// is disabled by the operator (user or orchestrator). A system usage-window
// directive is account-scoped and does not by itself retire the agent.
func (idx ProviderIndex) AgentBlocked(agent string) bool {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" || agent == "shell" {
		return false
	}
	if _, ok := idx.Agents[agent]; ok {
		return true
	}
	n, blocked := 0, 0
	for _, a := range idx.Reported {
		if !strings.EqualFold(a.Agent, agent) {
			continue
		}
		n++
		d, ok := idx.Accounts[a.ID]
		if ok && d.Provenance != store.ProvenanceSystem {
			blocked++
		}
	}
	return n > 0 && blocked == n
}

// AccountsHeld reports that every reported account of the agent is disabled.
// An agent-wide directive is left to AgentBlocked.
func (idx ProviderIndex) AccountsHeld(agent string) (store.Directive, bool) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" || agent == "shell" {
		return store.Directive{}, false
	}
	if _, ok := idx.Agents[agent]; ok {
		return store.Directive{}, false
	}
	var d store.Directive
	n := 0
	for _, a := range idx.Reported {
		if !strings.EqualFold(a.Agent, agent) {
			continue
		}
		n++
		ad, ok := idx.Accounts[a.ID]
		if !ok {
			return store.Directive{}, false
		}
		if n == 1 {
			d = ad
			continue
		}
		d = PreferDirective(d, ad)
	}
	return d, n > 0
}

// BlockInfo is the directive that blocks agent (AgentBlocked): its agent-wide one, else
// the tightest of its accounts' disables.
func (idx ProviderIndex) BlockInfo(agent string) (store.Directive, bool) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if d, ok := idx.Agents[agent]; ok {
		return d, true
	}
	if !idx.AgentBlocked(agent) {
		return store.Directive{}, false
	}
	var d store.Directive
	found := false
	for _, a := range idx.Reported {
		if !strings.EqualFold(a.Agent, agent) {
			continue
		}
		ad, ok := idx.Accounts[a.ID]
		if !ok {
			continue
		}
		if !found {
			d = ad
			found = true
			continue
		}
		d = PreferDirective(d, ad)
	}
	return d, found
}

// NextAccount picks the account work moves to when account skipID cannot take it. The
// accounts are in the person's order (Agents), and the first that fits wins: another
// usable, enabled account of the same agent (a signed-in one before one whose sign-in
// is unknown), so a conversation keeps its agent; then, when anyAgent, the first
// signed-in account of any other agent that is not blocked.
func (idx ProviderIndex) NextAccount(agent, skipID string, anyAgent bool) (protocol.AgentAccount, bool) {
	var sameUnknown, other *protocol.AgentAccount
	for i := range idx.Reported {
		a := idx.Reported[i]
		if a.ID == skipID || idx.AccountDisabled(a.ID) || !a.ChatUsable() {
			continue
		}
		if !strings.EqualFold(a.Agent, agent) {
			if anyAgent && other == nil && a.LoggedIn() && !idx.AgentBlocked(a.Agent) {
				other = &idx.Reported[i]
			}
			continue
		}
		if a.LoggedIn() {
			return a, true
		}
		if sameUnknown == nil {
			sameUnknown = &idx.Reported[i]
		}
	}
	if sameUnknown != nil {
		return *sameUnknown, true
	}
	if other != nil {
		return *other, true
	}
	return protocol.AgentAccount{}, false
}

// HeldBySystem reports an account disabled only by Syre itself (a used-up usage window,
// a subscription cooldown, an expired subscription), not by the operator. A chat aimed at
// such an account moves to the next usable account in the person's order
// (DecideProvider, NextAccount); with none it keeps the account, and sending warns of the window or
// reports the subscription's reason.
func (idx ProviderIndex) HeldBySystem(a protocol.AgentAccount) bool {
	d, ok := idx.Accounts[a.ID]
	return ok && d.Provenance == store.ProvenanceSystem && !idx.AgentBlocked(a.Agent)
}

// EnabledAccounts keeps the accounts that neither an account nor an agent disable rules out.
func (idx ProviderIndex) EnabledAccounts(accts []protocol.AgentAccount) []protocol.AgentAccount {
	out := make([]protocol.AgentAccount, 0, len(accts))
	for _, a := range accts {
		if idx.AccountDisabled(a.ID) || idx.AgentBlocked(a.Agent) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// AgentOfAccount is the canonical agent of reported account accountID ("" when unknown).
func (idx ProviderIndex) AgentOfAccount(accountID string) string {
	for _, a := range idx.Reported {
		if a.ID == accountID {
			if canon, ok := protocol.CanonicalAgent(a.Agent); ok {
				return canon
			}
			return strings.ToLower(strings.TrimSpace(a.Agent))
		}
	}
	return ""
}

// ProviderDecision is where a preferred agent and account should run.
// Wait means a pinned issue stays ready. An empty Agent with Wait false means
// any eligible agent.
type ProviderDecision struct {
	Agent        string
	AccountID    string
	Substitution string
	Wait         bool
	BlockedAgent string
	Until        *time.Time
}

// DecideProvider decides where work asking for agent and accountID runs, given the
// index's disables: the asked agent and account, a fallback or sibling account
// (with a substitution note), a wait (pinned work), or a block.
func DecideProvider(idx ProviderIndex, agent, accountID string, pinned bool, workers []store.Worker) ProviderDecision {
	agent = strings.TrimSpace(agent)
	accountID = strings.TrimSpace(accountID)
	if canon, ok := protocol.CanonicalAgent(agent); ok {
		agent = canon
	}
	if agent == "shell" {
		return ProviderDecision{Agent: agent, AccountID: accountID}
	}

	if accountID != "" && idx.AccountDisabled(accountID) {
		d := idx.Accounts[accountID]
		if agent == "" {
			agent = idx.AgentOfAccount(accountID)
		}
		// An operator disable of the whole agent wins over a usage window on one account.
		if !idx.AgentBlocked(agent) {
			if fb := usableFallback(idx, d.Params.Fallback, workers); fb != "" {
				return ProviderDecision{
					Agent: fb, Substitution: SubstitutionNote(accountID, fb, d.Until), Until: d.Until,
				}
			}
			// Work that is not pinned to its agent moves down the person's order, to
			// another agent when its own has no other account.
			if alt, ok := idx.NextAccount(agent, accountID, !pinned); ok {
				return ProviderDecision{
					Agent: alt.Agent, AccountID: alt.ID,
					Substitution: SubstitutionNote(accountID, alt.ID, d.Until), Until: d.Until,
				}
			}
			// A usage window with no sibling account stays on the requested agent.
			// The exhausted account id is not selected. An explicit chat keeps the
			// account the user aimed at, because this decision has no substitution.
			if !pinned && d.Provenance == store.ProvenanceSystem {
				return ProviderDecision{Agent: agent, Until: d.Until}
			}
			accountID = ""
			blocked := agent
			if blocked == "" {
				blocked = d.Target
			}
			if pinned {
				return ProviderDecision{Wait: true, Agent: agent, BlockedAgent: blocked, Until: d.Until}
			}
			return ProviderDecision{BlockedAgent: blocked, Until: d.Until}
		}
	}

	if agent != "" && idx.AgentBlocked(agent) {
		d, _ := idx.BlockInfo(agent)
		if fb := usableFallback(idx, d.Params.Fallback, workers); fb != "" {
			return ProviderDecision{
				Agent: fb, Substitution: SubstitutionNote(agent, fb, d.Until), Until: d.Until,
			}
		}
		if pinned {
			return ProviderDecision{Wait: true, Agent: agent, BlockedAgent: agent, Until: d.Until}
		}
		return ProviderDecision{BlockedAgent: agent, Until: d.Until}
	}
	// Every account is in a usage window. A pinned issue waits. An unpinned
	// task keeps the agent it asked for, so placement does not hop to another
	// installed agent solely because the subscription is exhausted.
	if pinned && agent != "" {
		if d, held := idx.AccountsHeld(agent); held {
			return ProviderDecision{Wait: true, Agent: agent, BlockedAgent: agent, Until: d.Until}
		}
	}
	return ProviderDecision{Agent: agent, AccountID: accountID}
}

// usableFallback is directive fallback fb, canonical, when it is not blocked and a
// machine has it installed ("" otherwise).
func usableFallback(idx ProviderIndex, fb string, workers []store.Worker) string {
	fb = strings.TrimSpace(fb)
	if fb == "" {
		return ""
	}
	canon, ok := protocol.CanonicalAgent(fb)
	if !ok {
		canon = strings.ToLower(fb)
	}
	if canon == "" || idx.AgentBlocked(canon) {
		return ""
	}
	for _, w := range workers {
		if slices.Contains(w.Agents, canon) {
			return canon
		}
	}
	return ""
}

// SubstitutionNote says that to ran in place of disabled from, and until when.
func SubstitutionNote(from, to string, until *time.Time) string {
	msg := fmt.Sprintf("substituted %s for %s", to, from)
	if until != nil {
		return msg + " (" + from + " disabled until " + until.UTC().Format(time.RFC3339) + ")"
	}
	return msg + " (" + from + " disabled)"
}
