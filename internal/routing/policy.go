package routing

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// IssueContext carries the issue attributes evaluated against RoutingMatcher.
type IssueContext struct {
	IssueID  string
	Kind     store.IssueKind
	Labels   []string
	Priority string
	EpicID   string
	EpicSID  string
}

// Input is the deterministic input to Evaluate.
type Input struct {
	Stage         string
	Issue         IssueContext
	ProviderIndex ProviderIndex
	// ActiveCounts tracks active sessions/tasks keyed by account ID (if non-empty)
	// and/or canonical agent name (lowercase).
	ActiveCounts map[string]int
	// MachineAccounts lists accounts reported on the target machine when evaluating
	// machine-local availability (e.g. best_on_machine or cross-review on author's worker).
	MachineAccounts []protocol.AgentAccount
	// MachineAgents optionally lists installed agents on the target machine.
	MachineAgents []string
	// Excluded optionally lists (agent, model) pairs to skip (e.g. previously
	// failed attempts when recovery triggers switch_model_or_agent). An entry
	// with an empty Model excludes all models for that Agent.
	Excluded []store.RoutingEntry
}

// matcherMatches reports that issue tk meets matcher m (nil matches every issue): one of
// its kinds and priorities, one of its labels, its epic.
func matcherMatches(m *store.RoutingMatcher, tk IssueContext) bool {
	if m == nil {
		return true
	}
	if len(m.Kinds) > 0 {
		matched := false
		for _, k := range m.Kinds {
			if strings.EqualFold(strings.TrimSpace(string(k)), strings.TrimSpace(string(tk.Kind))) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(m.Priority) > 0 {
		matched := false
		for _, p := range m.Priority {
			if strings.EqualFold(strings.TrimSpace(p), strings.TrimSpace(tk.Priority)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(m.Labels) > 0 {
		matched := false
		for _, want := range m.Labels {
			w := strings.TrimSpace(want)
			for _, have := range tk.Labels {
				if strings.EqualFold(w, strings.TrimSpace(have)) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	if epic := strings.TrimSpace(m.EpicID); epic != "" {
		if !strings.EqualFold(epic, strings.TrimSpace(tk.EpicID)) &&
			!strings.EqualFold(epic, strings.TrimSpace(tk.EpicSID)) {
			return false
		}
	}
	return true
}

// MatchingRule returns the first rule in policy for stage that matches tk.
func MatchingRule(policy *store.RoutingPolicy, stage string, tk IssueContext) (store.RoutingRule, int, bool) {
	if policy == nil {
		return store.RoutingRule{}, 0, false
	}
	stage = strings.ToLower(strings.TrimSpace(stage))
	rules := policy.Stages[stage]
	for i, rule := range rules {
		if matcherMatches(rule.Match, tk) {
			if rule.Strategy == "" {
				rule.Strategy = store.RoutingStrategyPriorityOrder
			}
			if rule.OnExhaustion == "" {
				rule.OnExhaustion = store.RoutingOnExhaustionFallbackToNext
			}
			return rule, i, true
		}
	}
	return store.RoutingRule{}, 0, false
}

// resolveEntryAgent is the canonical agent a pool entry names, or its account's agent
// (from the index's reports, else the machine's accounts).
func resolveEntryAgent(entry store.RoutingEntry, idx ProviderIndex, machineAccounts []protocol.AgentAccount) string {
	if a := strings.TrimSpace(entry.Agent); a != "" {
		if canon, ok := protocol.CanonicalAgent(a); ok {
			return canon
		}
		return strings.ToLower(a)
	}
	if entry.AccountID != "" {
		if a := idx.AgentOfAccount(entry.AccountID); a != "" {
			return a
		}
		for _, ma := range machineAccounts {
			if ma.ID == entry.AccountID {
				if canon, ok := protocol.CanonicalAgent(ma.Agent); ok {
					return canon
				}
				return strings.ToLower(strings.TrimSpace(ma.Agent))
			}
		}
	}
	return ""
}

// EntryLabel names a pool entry in a decision's reason: account or agent, model, effort.
func EntryLabel(entry store.RoutingEntry, resolvedAgent string) string {
	var parts []string
	if entry.AccountID != "" {
		parts = append(parts, entry.AccountID)
	} else if resolvedAgent != "" {
		parts = append(parts, resolvedAgent)
	}
	if entry.Model != "" {
		parts = append(parts, entry.Model)
	}
	if entry.Effort != "" {
		parts = append(parts, entry.Effort)
	}
	if len(parts) == 0 {
		return "entry"
	}
	return strings.Join(parts, "/")
}

// entryExhaustionState reports whether entry is currently disabled/exhausted in idx.
// exhaustedWithReset is true when the disable has a future resets_at timestamp.
func entryExhaustionState(idx ProviderIndex, entry store.RoutingEntry, resolvedAgent string) (disabled bool, exhaustedWithReset bool, resetsAt *time.Time, reason string) {
	now := idx.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if entry.AccountID != "" {
		if d, ok := idx.Accounts[entry.AccountID]; ok {
			r := strings.TrimSpace(d.Reason)
			if r == "" {
				r = "account disabled"
			}
			if d.Until != nil && d.Until.After(now) {
				u := d.Until.UTC()
				return true, true, &u, r
			}
			return true, false, nil, r
		}
		// Fallback check against idx.Reported in case idx was constructed directly with reported accounts.
		for _, a := range idx.Reported {
			if a.ID == entry.AccountID {
				if u, ex := a.ExhaustedWindow(now); ex {
					r := "usage window exhausted"
					if u.Window != "" {
						r = "usage window " + u.Window + " exhausted"
					}
					if u.ResetsAt != nil && u.ResetsAt.After(now) {
						t := u.ResetsAt.UTC()
						return true, true, &t, r
					}
					return true, false, nil, r
				}
				break
			}
		}
		if resolvedAgent != "" && idx.AgentBlocked(resolvedAgent) {
			d, _ := idx.BlockInfo(resolvedAgent)
			r := strings.TrimSpace(d.Reason)
			if r == "" {
				r = resolvedAgent + " disabled"
			}
			if d.Until != nil && d.Until.After(now) {
				u := d.Until.UTC()
				return true, true, &u, r
			}
			return true, false, nil, r
		}
		return false, false, nil, ""
	}

	if resolvedAgent == "" {
		return false, false, nil, ""
	}
	if idx.AgentBlocked(resolvedAgent) {
		d, _ := idx.BlockInfo(resolvedAgent)
		r := strings.TrimSpace(d.Reason)
		if r == "" {
			r = resolvedAgent + " disabled"
		}
		if d.Until != nil && d.Until.After(now) {
			u := d.Until.UTC()
			return true, true, &u, r
		}
		return true, false, nil, r
	}
	if d, held := idx.AccountsHeld(resolvedAgent); held {
		r := strings.TrimSpace(d.Reason)
		if r == "" {
			r = "usage window exhausted"
		}
		if d.Until != nil && d.Until.After(now) {
			u := d.Until.UTC()
			return true, true, &u, r
		}
		return true, false, nil, r
	}
	// Direct reported check when idx.Accounts wasn't populated (e.g. unit test fixtures).
	matchedAccounts := 0
	exhaustedAccounts := 0
	var earliest *time.Time
	exhaustedReason := "usage window exhausted"
	for _, a := range idx.Reported {
		if !strings.EqualFold(a.Agent, resolvedAgent) {
			continue
		}
		matchedAccounts++
		if u, ex := a.ExhaustedWindow(now); ex {
			exhaustedAccounts++
			if u.Window != "" {
				exhaustedReason = "usage window " + u.Window + " exhausted"
			}
			if u.ResetsAt != nil && u.ResetsAt.After(now) {
				t := u.ResetsAt.UTC()
				if earliest == nil || t.Before(*earliest) {
					earliest = &t
				}
			}
		}
	}
	if matchedAccounts > 0 && exhaustedAccounts == matchedAccounts {
		return true, earliest != nil, earliest, exhaustedReason
	}
	return false, false, nil, ""
}

// entryAvailableOnMachine reports whether entry's account/agent is logged in and
// available on the target machine. Returns the matched account ID (when known).
func entryAvailableOnMachine(entry store.RoutingEntry, resolvedAgent string, machineAccounts []protocol.AgentAccount, machineAgents []string, idx ProviderIndex) (string, bool) {
	if len(machineAccounts) > 0 {
		if entry.AccountID != "" {
			for _, a := range machineAccounts {
				if a.ID != entry.AccountID {
					continue
				}
				if resolvedAgent != "" && !strings.EqualFold(a.Agent, resolvedAgent) {
					return "", false
				}
				if a.LoggedIn() && a.ChatUsable() {
					return a.ID, true
				}
				return "", false
			}
			// A subscription: injectable on any machine that has the agent installed.
			for _, vp := range idx.Subscriptions {
				if vp.ID != entry.AccountID {
					continue
				}
				if resolvedAgent != "" && !strings.EqualFold(vp.Provider, resolvedAgent) {
					return "", false
				}
				if len(machineAgents) == 0 || slices.Contains(machineAgents, strings.ToLower(vp.Provider)) {
					return vp.ID, true
				}
				return "", false
			}
			return "", false
		}
		// Agent-level entry: prefer non-exhausted default, then non-exhausted logged-in,
		// then any logged-in account (exhaustion is checked separately for wait_for_reset).
		var fallbackLoggedIn *protocol.AgentAccount
		var nonExhausted *protocol.AgentAccount
		for i := range machineAccounts {
			a := machineAccounts[i]
			if !strings.EqualFold(a.Agent, resolvedAgent) {
				continue
			}
			if !a.LoggedIn() || !a.ChatUsable() {
				continue
			}
			if fallbackLoggedIn == nil {
				fallbackLoggedIn = &machineAccounts[i]
			}
			dis, _, _, _ := entryExhaustionState(idx, store.RoutingEntry{AccountID: a.ID, Agent: resolvedAgent}, resolvedAgent)
			if !dis {
				if a.IsDefault {
					return a.ID, true
				}
				if nonExhausted == nil {
					nonExhausted = &machineAccounts[i]
				}
			}
		}
		if nonExhausted != nil {
			return nonExhausted.ID, true
		}
		if fallbackLoggedIn != nil {
			return fallbackLoggedIn.ID, true
		}
		// Fallback to a subscription for this provider when the agent is installed on the machine.
		if resolvedAgent != "" && (len(machineAgents) == 0 || slices.Contains(machineAgents, resolvedAgent)) {
			for _, vp := range idx.Subscriptions {
				if !strings.EqualFold(vp.Provider, resolvedAgent) {
					continue
				}
				if vp.Status == protocol.SubscriptionStatusActive {
					return vp.ID, true
				}
			}
		}
		return "", false
	}

	if entry.AccountID == "" && resolvedAgent != "" && len(machineAgents) > 0 {
		if slices.Contains(machineAgents, resolvedAgent) {
			return "", true
		}
	}
	return "", false
}

// entryActiveCount is how many sessions the entry's account (else its agent) runs.
func entryActiveCount(counts map[string]int, entry store.RoutingEntry, resolvedAgent string) int {
	if len(counts) == 0 {
		return 0
	}
	if entry.AccountID != "" {
		if c, ok := counts[entry.AccountID]; ok {
			return c
		}
	}
	if resolvedAgent != "" {
		return counts[resolvedAgent]
	}
	return 0
}

// entryExcluded reports that a prior failure excludes the entry: an excluded pair with
// its agent and the same model (or no model on either side).
func entryExcluded(entry store.RoutingEntry, resolvedAgent string, excluded []store.RoutingEntry, idx ProviderIndex, machineAccounts []protocol.AgentAccount) bool {
	if len(excluded) == 0 || resolvedAgent == "" {
		return false
	}
	entryModel := strings.TrimSpace(entry.Model)
	for _, ex := range excluded {
		exAgent := resolveEntryAgent(ex, idx, machineAccounts)
		if exAgent == "" || !strings.EqualFold(exAgent, resolvedAgent) {
			continue
		}
		exModel := strings.TrimSpace(ex.Model)
		if exModel == "" || entryModel == "" || strings.EqualFold(exModel, entryModel) {
			return true
		}
	}
	return false
}

// Evaluate deterministically selects a RoutingEntry (or returns a
// WaitForReset decision) for in.Stage and in.Issue.
func Evaluate(policy *store.RoutingPolicy, in Input) fleetapi.RoutingDecision {
	stage := strings.ToLower(strings.TrimSpace(in.Stage))
	rule, ruleIdx, ok := MatchingRule(policy, stage, in.Issue)
	if !ok {
		return fleetapi.RoutingDecision{Matched: false, Stage: stage}
	}

	base := fleetapi.RoutingDecision{
		Matched:      true,
		Stage:        stage,
		RuleName:     rule.Name,
		RuleIndex:    ruleIdx,
		Strategy:     rule.Strategy,
		OnExhaustion: rule.OnExhaustion,
	}

	switch rule.Strategy {
	case store.RoutingStrategyBestOnMachine:
		return evaluateBestOnMachine(base, rule, in)
	case store.RoutingStrategyLoadBalanceEven:
		return evaluateLoadBalanceEven(base, rule, in)
	default:
		return evaluatePriorityOrder(base, rule, in)
	}
}

// evaluatePriorityOrder picks the first eligible pool entry, or waits for the first
// exhausted one when the rule waits for resets.
func evaluatePriorityOrder(base fleetapi.RoutingDecision, rule store.RoutingRule, in Input) fleetapi.RoutingDecision {
	machineScoped := len(in.MachineAccounts) > 0
	excludedCount := 0
	for i, raw := range rule.Pool {
		agent := resolveEntryAgent(raw, in.ProviderIndex, in.MachineAccounts)
		entry := raw
		entry.Agent = agent

		if entryExcluded(entry, agent, in.Excluded, in.ProviderIndex, in.MachineAccounts) {
			excludedCount++
			continue
		}

		if machineScoped {
			acctID, avail := entryAvailableOnMachine(entry, agent, in.MachineAccounts, in.MachineAgents, in.ProviderIndex)
			if !avail {
				continue
			}
			if entry.AccountID == "" && acctID != "" {
				entry.AccountID = acctID
			}
		}

		disabled, exWithReset, resetsAt, why := entryExhaustionState(in.ProviderIndex, entry, agent)
		if disabled {
			if rule.OnExhaustion == store.RoutingOnExhaustionWaitForReset && exWithReset {
				blocked := entry
				base.WaitForReset = true
				base.ResetsAt = resetsAt
				base.BlockedEntry = &blocked
				base.PoolIndex = i
				base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", EntryLabel(entry, agent), resetsAt.UTC().Format(time.RFC3339), why)
				return base
			}
			continue
		}

		base.Selected = entry
		base.PoolIndex = i
		base.Reason = fmt.Sprintf("selected %s via %s (pool[%d])", EntryLabel(entry, agent), rule.Strategy, i)
		return base
	}

	if excludedCount > 0 && excludedCount == len(rule.Pool) {
		base.Reason = "all entries in routing pool were excluded by prior failures"
	} else if excludedCount > 0 {
		base.Reason = fmt.Sprintf("no eligible entry in routing pool (%d excluded by prior failures)", excludedCount)
	} else {
		base.Reason = "no eligible entry in routing pool"
	}
	return base
}

// evaluateLoadBalanceEven picks the eligible pool entry with the fewest active sessions,
// or waits for the earliest reset when the rule waits for resets.
func evaluateLoadBalanceEven(base fleetapi.RoutingDecision, rule store.RoutingRule, in Input) fleetapi.RoutingDecision {
	machineScoped := len(in.MachineAccounts) > 0
	bestIdx := -1
	bestCount := 0
	var bestEntry store.RoutingEntry
	var bestAgent string

	var earliestReset *time.Time
	var firstExhausted *store.RoutingEntry
	var firstExhaustedAgent string
	var firstExhaustedWhy string
	excludedCount := 0

	for i, raw := range rule.Pool {
		agent := resolveEntryAgent(raw, in.ProviderIndex, in.MachineAccounts)
		entry := raw
		entry.Agent = agent

		if entryExcluded(entry, agent, in.Excluded, in.ProviderIndex, in.MachineAccounts) {
			excludedCount++
			continue
		}

		if machineScoped {
			acctID, avail := entryAvailableOnMachine(entry, agent, in.MachineAccounts, in.MachineAgents, in.ProviderIndex)
			if !avail {
				continue
			}
			if entry.AccountID == "" && acctID != "" {
				entry.AccountID = acctID
			}
		}

		disabled, exWithReset, resetsAt, why := entryExhaustionState(in.ProviderIndex, entry, agent)
		if disabled {
			if exWithReset && resetsAt != nil {
				if earliestReset == nil || resetsAt.Before(*earliestReset) {
					t := resetsAt.UTC()
					earliestReset = &t
					cp := entry
					firstExhausted = &cp
					firstExhaustedAgent = agent
					firstExhaustedWhy = why
				}
			}
			continue
		}

		c := entryActiveCount(in.ActiveCounts, entry, agent)
		if bestIdx == -1 || c < bestCount {
			bestIdx = i
			bestCount = c
			bestEntry = entry
			bestAgent = agent
		}
	}

	if bestIdx >= 0 {
		base.Selected = bestEntry
		base.PoolIndex = bestIdx
		base.Reason = fmt.Sprintf("selected %s via load_balance_even (active=%d, pool[%d])", EntryLabel(bestEntry, bestAgent), bestCount, bestIdx)
		return base
	}

	if rule.OnExhaustion == store.RoutingOnExhaustionWaitForReset && earliestReset != nil && firstExhausted != nil {
		base.WaitForReset = true
		base.ResetsAt = earliestReset
		base.BlockedEntry = firstExhausted
		base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", EntryLabel(*firstExhausted, firstExhaustedAgent), earliestReset.UTC().Format(time.RFC3339), firstExhaustedWhy)
		return base
	}

	if excludedCount > 0 && excludedCount == len(rule.Pool) {
		base.Reason = "all entries in routing pool were excluded by prior failures"
	} else if excludedCount > 0 {
		base.Reason = fmt.Sprintf("no eligible entry in routing pool (%d excluded by prior failures)", excludedCount)
	} else {
		base.Reason = "no eligible entry in routing pool"
	}
	return base
}

// evaluateBestOnMachine picks the first pool entry logged in on the target machine, or
// waits for the first exhausted one when the rule waits for resets.
func evaluateBestOnMachine(base fleetapi.RoutingDecision, rule store.RoutingRule, in Input) fleetapi.RoutingDecision {
	excludedCount := 0
	for i, raw := range rule.Pool {
		agent := resolveEntryAgent(raw, in.ProviderIndex, in.MachineAccounts)
		entry := raw
		entry.Agent = agent

		if entryExcluded(entry, agent, in.Excluded, in.ProviderIndex, in.MachineAccounts) {
			excludedCount++
			continue
		}

		acctID, avail := entryAvailableOnMachine(entry, agent, in.MachineAccounts, in.MachineAgents, in.ProviderIndex)
		if !avail {
			continue
		}
		if entry.AccountID == "" && acctID != "" {
			entry.AccountID = acctID
		}

		disabled, exWithReset, resetsAt, why := entryExhaustionState(in.ProviderIndex, entry, agent)
		if disabled {
			if rule.OnExhaustion == store.RoutingOnExhaustionWaitForReset && exWithReset {
				blocked := entry
				base.WaitForReset = true
				base.ResetsAt = resetsAt
				base.BlockedEntry = &blocked
				base.PoolIndex = i
				base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", EntryLabel(entry, agent), resetsAt.UTC().Format(time.RFC3339), why)
				return base
			}
			continue
		}

		base.Selected = entry
		base.PoolIndex = i
		base.Reason = fmt.Sprintf("selected %s via best_on_machine (pool[%d])", EntryLabel(entry, agent), i)
		return base
	}

	if excludedCount > 0 && excludedCount == len(rule.Pool) {
		base.Reason = "all entries in routing pool were excluded by prior failures"
	} else if excludedCount > 0 {
		base.Reason = fmt.Sprintf("no logged-in eligible entry available on target machine (%d excluded by prior failures)", excludedCount)
	} else {
		base.Reason = "no logged-in eligible entry available on target machine"
	}
	return base
}

// IssueStage determines the declarative routing stage for an issue from
// its labels ("plan"/"stage:plan" -> plan, "verify"/"stage:verify" -> verify,
// otherwise implement) (SYR-GAQXS).
func IssueStage(tk store.Issue) string {
	for _, raw := range tk.Labels {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case store.RoutingStagePlan, "stage:" + store.RoutingStagePlan:
			return store.RoutingStagePlan
		case store.RoutingStageVerify, "stage:" + store.RoutingStageVerify:
			return store.RoutingStageVerify
		}
	}
	return store.RoutingStageImplement
}

// DispatchStage determines the declarative routing stage for a
// DispatchRequest (SYR-GAQXS). Precedence: explicit req.Stage > ApprovalModePlan
// > req.Kind ("verify"|"plan") > issue labels > "implement" (when issue-backed).
func DispatchStage(req fleetapi.DispatchRequest, tk *store.Issue) string {
	if st := strings.ToLower(strings.TrimSpace(req.Stage)); store.ValidRoutingStage(st) {
		return st
	}
	if protocol.CanonicalApprovalMode(req.ApprovalMode) == protocol.ApprovalModePlan {
		return store.RoutingStagePlan
	}
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case store.RoutingStageVerify:
		return store.RoutingStageVerify
	case store.RoutingStagePlan:
		return store.RoutingStagePlan
	}
	if tk != nil {
		return IssueStage(*tk)
	}
	return ""
}
