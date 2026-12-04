package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const (
	// routingPolicySetting stores the JSON-encoded fleet default RoutingPolicy in settings (SYR-7PHCM).
	routingPolicySetting = "routing_policy"
)

// RoutingTicketContext carries the ticket attributes evaluated against RoutingMatcher.
type RoutingTicketContext struct {
	TicketID string
	Kind     string
	Labels   []string
	Priority string
	EpicID   string
	EpicSID  string
}

// RoutingInput is the deterministic input to evaluateRoutingPolicy.
type RoutingInput struct {
	Stage         string
	Ticket        RoutingTicketContext
	ProviderIndex providerIndex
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

// RoutingDecision is the deterministic result of evaluating a RoutingPolicy for a stage.
type RoutingDecision struct {
	Matched      bool                `json:"matched"`
	Stage        string              `json:"stage,omitempty"`
	RuleName     string              `json:"rule_name,omitempty"`
	RuleIndex    int                 `json:"rule_index,omitzero"`
	Strategy     string              `json:"strategy,omitempty"`
	OnExhaustion string              `json:"on_exhaustion,omitempty"`
	Selected     store.RoutingEntry  `json:"selected,omitzero"`
	PoolIndex    int                 `json:"pool_index,omitzero"`
	WaitForReset bool                `json:"wait_for_reset,omitzero"`
	ResetsAt     *time.Time          `json:"resets_at,omitzero"`
	BlockedEntry *store.RoutingEntry `json:"blocked_entry,omitzero"`
	Reason       string              `json:"reason,omitempty"`
}

func fleetRoutingPolicyFromMap(saved map[string]string) *store.RoutingPolicy {
	raw := strings.TrimSpace(saved[routingPolicySetting])
	if raw == "" {
		return nil
	}
	var p store.RoutingPolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	return store.NormalizeRoutingPolicy(&p)
}

func (h *Hub) fleetRoutingPolicy(ctx context.Context) *store.RoutingPolicy {
	if h == nil || h.store == nil {
		return nil
	}
	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return nil
	}
	return fleetRoutingPolicyFromMap(saved)
}

// mergeRoutingPolicies overlays project-level stage rules onto the fleet default.
// Any stage with rules on project overrides that stage from fleet; stages not
// specified on project inherit from fleet.
func mergeRoutingPolicies(fleet, project *store.RoutingPolicy) *store.RoutingPolicy {
	fleet = store.NormalizeRoutingPolicy(fleet)
	project = store.NormalizeRoutingPolicy(project)
	if fleet == nil && project == nil {
		return nil
	}
	stages := make(map[string][]store.RoutingRule)
	if fleet != nil {
		for st, rules := range fleet.Stages {
			if len(rules) > 0 {
				cp := make([]store.RoutingRule, len(rules))
				copy(cp, rules)
				stages[st] = cp
			}
		}
	}
	if project != nil {
		for st, rules := range project.Stages {
			if len(rules) > 0 {
				cp := make([]store.RoutingRule, len(rules))
				copy(cp, rules)
				stages[st] = cp
			}
		}
	}
	if len(stages) == 0 {
		return nil
	}
	return &store.RoutingPolicy{Stages: stages}
}

func (h *Hub) effectiveRoutingPolicy(ctx context.Context, projectID string) *store.RoutingPolicy {
	fleet := h.fleetRoutingPolicy(ctx)
	if h == nil || h.store == nil || strings.TrimSpace(projectID) == "" {
		return fleet
	}
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return fleet
	}
	return mergeRoutingPolicies(fleet, proj.RoutingPolicy)
}

func routingMatcherMatches(m *store.RoutingMatcher, tk RoutingTicketContext) bool {
	if m == nil {
		return true
	}
	if len(m.Kinds) > 0 {
		matched := false
		for _, k := range m.Kinds {
			if strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(tk.Kind)) {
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

// matchingRoutingRule returns the first rule in policy for stage that matches tk.
func matchingRoutingRule(policy *store.RoutingPolicy, stage string, tk RoutingTicketContext) (store.RoutingRule, int, bool) {
	if policy == nil {
		return store.RoutingRule{}, 0, false
	}
	stage = strings.ToLower(strings.TrimSpace(stage))
	rules := policy.Stages[stage]
	for i, rule := range rules {
		if routingMatcherMatches(rule.Match, tk) {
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

func resolveEntryAgent(entry store.RoutingEntry, idx providerIndex, machineAccounts []protocol.AgentAccount) string {
	if a := strings.TrimSpace(entry.Agent); a != "" {
		if canon, ok := canonicalAgent(a); ok {
			return canon
		}
		return strings.ToLower(a)
	}
	if entry.AccountID != "" {
		if a := agentOfAccount(idx, entry.AccountID); a != "" {
			return a
		}
		for _, ma := range machineAccounts {
			if ma.ID == entry.AccountID {
				if canon, ok := canonicalAgent(ma.Agent); ok {
					return canon
				}
				return strings.ToLower(strings.TrimSpace(ma.Agent))
			}
		}
	}
	return ""
}

func routingEntryLabel(entry store.RoutingEntry, resolvedAgent string) string {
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
func entryExhaustionState(idx providerIndex, entry store.RoutingEntry, resolvedAgent string) (disabled bool, exhaustedWithReset bool, resetsAt *time.Time, reason string) {
	now := idx.now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if entry.AccountID != "" {
		if d, ok := idx.accounts[entry.AccountID]; ok {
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
		// Fallback check against idx.reported in case idx was constructed directly with reported accounts.
		for _, a := range idx.reported {
			if a.ID == entry.AccountID {
				if u, ex := exhaustedWindow(a, now); ex {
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
		if resolvedAgent != "" && idx.agentBlocked(resolvedAgent) {
			d, _ := idx.blockInfo(resolvedAgent)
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
	if idx.agentBlocked(resolvedAgent) {
		d, _ := idx.blockInfo(resolvedAgent)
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
	if d, held := idx.accountsHeld(resolvedAgent); held {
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
	// Direct reported check when idx.accounts wasn't populated (e.g. unit test fixtures).
	matchedAccounts := 0
	exhaustedAccounts := 0
	var earliest *time.Time
	exhaustedReason := "usage window exhausted"
	for _, a := range idx.reported {
		if !strings.EqualFold(a.Agent, resolvedAgent) {
			continue
		}
		matchedAccounts++
		if u, ex := exhaustedWindow(a, now); ex {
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
func entryAvailableOnMachine(entry store.RoutingEntry, resolvedAgent string, machineAccounts []protocol.AgentAccount, machineAgents []string, idx providerIndex) (string, bool) {
	if len(machineAccounts) > 0 {
		if entry.AccountID != "" {
			for _, a := range machineAccounts {
				if a.ID != entry.AccountID {
					continue
				}
				if resolvedAgent != "" && !strings.EqualFold(a.Agent, resolvedAgent) {
					return "", false
				}
				if accountLoggedIn(a) && accountChatUsable(a) {
					return a.ID, true
				}
				return "", false
			}
			// Centralized Credential Vault profile: injectable on any machine that has the agent installed.
			for _, vp := range idx.vaultProfiles {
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
			if !accountLoggedIn(a) || !accountChatUsable(a) {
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
		// Fallback to a centralized Credential Vault profile for this provider when the agent is installed on the machine.
		if resolvedAgent != "" && (len(machineAgents) == 0 || slices.Contains(machineAgents, resolvedAgent)) {
			for _, vp := range idx.vaultProfiles {
				if !strings.EqualFold(vp.Provider, resolvedAgent) {
					continue
				}
				if vp.Status == store.CredStatusActive {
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

func entryExcluded(entry store.RoutingEntry, resolvedAgent string, excluded []store.RoutingEntry, idx providerIndex, machineAccounts []protocol.AgentAccount) bool {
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

// evaluateRoutingPolicy deterministically selects a RoutingEntry (or returns a
// WaitForReset decision) for in.Stage and in.Ticket.
func evaluateRoutingPolicy(policy *store.RoutingPolicy, in RoutingInput) RoutingDecision {
	stage := strings.ToLower(strings.TrimSpace(in.Stage))
	rule, ruleIdx, ok := matchingRoutingRule(policy, stage, in.Ticket)
	if !ok {
		return RoutingDecision{Matched: false, Stage: stage}
	}

	base := RoutingDecision{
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

func evaluatePriorityOrder(base RoutingDecision, rule store.RoutingRule, in RoutingInput) RoutingDecision {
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
				base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", routingEntryLabel(entry, agent), resetsAt.UTC().Format(time.RFC3339), why)
				return base
			}
			continue
		}

		base.Selected = entry
		base.PoolIndex = i
		base.Reason = fmt.Sprintf("selected %s via %s (pool[%d])", routingEntryLabel(entry, agent), rule.Strategy, i)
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

func evaluateLoadBalanceEven(base RoutingDecision, rule store.RoutingRule, in RoutingInput) RoutingDecision {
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
		base.Reason = fmt.Sprintf("selected %s via load_balance_even (active=%d, pool[%d])", routingEntryLabel(bestEntry, bestAgent), bestCount, bestIdx)
		return base
	}

	if rule.OnExhaustion == store.RoutingOnExhaustionWaitForReset && earliestReset != nil && firstExhausted != nil {
		base.WaitForReset = true
		base.ResetsAt = earliestReset
		base.BlockedEntry = firstExhausted
		base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", routingEntryLabel(*firstExhausted, firstExhaustedAgent), earliestReset.UTC().Format(time.RFC3339), firstExhaustedWhy)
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

func evaluateBestOnMachine(base RoutingDecision, rule store.RoutingRule, in RoutingInput) RoutingDecision {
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
				base.Reason = fmt.Sprintf("waiting for %s reset at %s (%s)", routingEntryLabel(entry, agent), resetsAt.UTC().Format(time.RFC3339), why)
				return base
			}
			continue
		}

		base.Selected = entry
		base.PoolIndex = i
		base.Reason = fmt.Sprintf("selected %s via best_on_machine (pool[%d])", routingEntryLabel(entry, agent), i)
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

// --- Hub runtime helpers -------------------------------------------------------

func (h *Hub) activeRoutingCounts(ctx context.Context) map[string]int {
	counts := map[string]int{}
	if h == nil || h.store == nil {
		return counts
	}
	if sessions, err := h.store.ListChatSessions(ctx, 500); err == nil {
		for _, cs := range sessions {
			if cs.Backend != store.ChatBackendAgent {
				continue
			}
			switch cs.Status {
			case protocol.ChatStatusStarting, protocol.ChatStatusWorking, protocol.ChatStatusAwaitingDecision:
				if id := strings.TrimSpace(cs.AccountID); id != "" {
					counts[id]++
				}
				if ag := strings.ToLower(strings.TrimSpace(cs.Agent)); ag != "" {
					counts[ag]++
				}
			}
		}
	}
	for _, status := range []string{protocol.TaskStatusAssigned, protocol.TaskStatusRunning} {
		if tasks, err := h.store.ListTasks(ctx, status, "", 500); err == nil {
			for _, t := range tasks {
				if t.ParentChatID != "" {
					continue // already counted via its chat session
				}
				if ag := strings.ToLower(strings.TrimSpace(t.Agent)); ag != "" && ag != "shell" {
					counts[ag]++
				}
			}
		}
	}
	return counts
}

func (h *Hub) routingTicketContext(ctx context.Context, tk store.Ticket, projectTickets []store.Ticket) RoutingTicketContext {
	rc := RoutingTicketContext{
		TicketID: tk.ID,
		Kind:     tk.Kind,
		Labels:   tk.Labels,
		Priority: tk.Priority,
	}
	if tk.ParentID == "" {
		return rc
	}
	byID := make(map[string]store.Ticket, len(projectTickets)+1)
	for _, t := range projectTickets {
		byID[t.ID] = t
	}
	if len(projectTickets) == 0 && h != nil && h.store != nil && tk.ProjectID != "" {
		if all, err := h.store.ListTickets(ctx, store.TicketFilter{ProjectID: tk.ProjectID, Limit: 2000}); err == nil {
			for _, t := range all {
				byID[t.ID] = t
			}
		}
	}
	byID[tk.ID] = tk
	if epic, _ := resolveTicketAncestors(tk, byID); epic != nil {
		rc.EpicID = epic.ID
		rc.EpicSID = epic.SID
	}
	return rc
}

// ticketRoutingStage determines the declarative routing stage for a ticket from
// its labels ("plan"/"stage:plan" -> plan, "verify"/"stage:verify" -> verify,
// otherwise implement) (SYR-GAQXS).
func ticketRoutingStage(tk store.Ticket) string {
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

// dispatchRoutingStage determines the declarative routing stage for a
// DispatchRequest (SYR-GAQXS). Precedence: explicit req.Stage > ApprovalModePlan
// > req.Kind ("verify"|"plan") > ticket labels > "implement" (when ticket-backed).
func dispatchRoutingStage(req DispatchRequest, tk *store.Ticket) string {
	if st := strings.ToLower(strings.TrimSpace(req.Stage)); store.ValidRoutingStage(st) {
		return st
	}
	if strings.EqualFold(strings.TrimSpace(req.ApprovalMode), protocol.ApprovalModePlan) {
		return store.RoutingStagePlan
	}
	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case store.RoutingStageVerify:
		return store.RoutingStageVerify
	case store.RoutingStagePlan:
		return store.RoutingStagePlan
	}
	if tk != nil {
		return ticketRoutingStage(*tk)
	}
	return ""
}

// StageRoutingRequest describes a deterministic stage routing lookup (SYR-GAQXS).
// Callers may specify ProjectID, an optional Ticket, TargetWorkerID, and/or
// WorkerSelector (e.g. OS/machine constraints for verify stage).
type StageRoutingRequest struct {
	Stage          string
	ProjectID      string
	Ticket         *store.Ticket
	TargetWorkerID string
	WorkerSelector WorkerSelector
}

// StageRoutingResult pairs the RoutingDecision with the resolved target WorkerID
// when machine/OS constraints or a target host were evaluated.
type StageRoutingResult struct {
	Decision RoutingDecision `json:"decision"`
	WorkerID string          `json:"worker_id,omitempty"`
}

func hasWorkerSelectorConstraints(sel WorkerSelector) bool {
	return strings.TrimSpace(sel.WorkerID) != "" ||
		strings.TrimSpace(sel.Name) != "" ||
		strings.TrimSpace(sel.HostGroup) != "" ||
		strings.TrimSpace(sel.OS) != "" ||
		strings.TrimSpace(sel.Arch) != "" ||
		strings.TrimSpace(sel.Virtualization) != "" ||
		len(sel.RequiredTools) > 0 ||
		len(sel.RequiredAuth) > 0 ||
		sel.MinRAMMB > 0 ||
		sel.MinDiskFreeGB > 0 ||
		sel.TmpTmpfs != nil ||
		len(sel.Tags) > 0 ||
		sel.wantsGPU() ||
		sel.Container
}

// ResolveStageRouting deterministically evaluates the effective RoutingPolicy
// for req.Stage (plan, implement, verify, review, orchestrate), honoring target
// host and OS/machine selector constraints when provided (SYR-GAQXS).
func (h *Hub) ResolveStageRouting(ctx context.Context, req StageRoutingRequest) StageRoutingResult {
	stage := strings.ToLower(strings.TrimSpace(req.Stage))
	if h == nil || !store.ValidRoutingStage(stage) {
		return StageRoutingResult{Decision: RoutingDecision{Matched: false, Stage: stage}}
	}
	projectID := strings.TrimSpace(req.ProjectID)
	var tkCtx RoutingTicketContext
	if req.Ticket != nil {
		if projectID == "" {
			projectID = req.Ticket.ProjectID
		}
		tkCtx = h.routingTicketContext(ctx, *req.Ticket, nil)
	}
	policy := h.effectiveRoutingPolicy(ctx, projectID)
	if policy == nil {
		return StageRoutingResult{Decision: RoutingDecision{Matched: false, Stage: stage}}
	}
	rule, ruleIdx, matched := matchingRoutingRule(policy, stage, tkCtx)
	if !matched {
		return StageRoutingResult{Decision: RoutingDecision{Matched: false, Stage: stage}}
	}

	idx, _ := h.loadProviderIndex(ctx)
	activeCounts := h.activeRoutingCounts(ctx)

	targetID := firstNonEmpty(strings.TrimSpace(req.TargetWorkerID), strings.TrimSpace(req.WorkerSelector.WorkerID))
	if targetID != "" {
		w, err := h.store.GetWorker(ctx, targetID)
		if err != nil {
			return StageRoutingResult{
				Decision: RoutingDecision{
					Matched:      true,
					Stage:        stage,
					RuleName:     rule.Name,
					RuleIndex:    ruleIdx,
					Strategy:     rule.Strategy,
					OnExhaustion: rule.OnExhaustion,
					Reason:       "target worker not found",
				},
			}
		}
		if hasWorkerSelectorConstraints(req.WorkerSelector) {
			if why := selectorMismatchOpts(w, nil, req.WorkerSelector, "", "", true); why != "" {
				return StageRoutingResult{
					Decision: RoutingDecision{
						Matched:      true,
						Stage:        stage,
						RuleName:     rule.Name,
						RuleIndex:    ruleIdx,
						Strategy:     rule.Strategy,
						OnExhaustion: rule.OnExhaustion,
						Reason:       "target worker does not satisfy machine/OS constraints: " + why,
					},
				}
			}
		}
		rd := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:           stage,
			Ticket:          tkCtx,
			ProviderIndex:   idx,
			ActiveCounts:    activeCounts,
			MachineAccounts: h.workerAccounts(ctx, w.ID),
			MachineAgents:   w.Agents,
		})
		return StageRoutingResult{Decision: rd, WorkerID: w.ID}
	}

	if hasWorkerSelectorConstraints(req.WorkerSelector) {
		workers := h.schedulingWorkers(ctx)
		if req.Ticket != nil {
			workers, _ = filterScope(workers, h.ticketScope(ctx, req.Ticket.ID))
		}
		matching := make([]store.Worker, 0, len(workers))
		for _, w := range workers {
			if selectorMismatchOpts(w, nil, req.WorkerSelector, "", "", true) == "" {
				matching = append(matching, w)
			}
		}
		if len(matching) == 0 {
			return StageRoutingResult{
				Decision: RoutingDecision{
					Matched:      true,
					Stage:        stage,
					RuleName:     rule.Name,
					RuleIndex:    ruleIdx,
					Strategy:     rule.Strategy,
					OnExhaustion: rule.OnExhaustion,
					Reason:       "no online worker satisfies machine/OS constraints",
				},
			}
		}
		counts := h.ActiveTaskCounts()
		if rule.Strategy == store.RoutingStrategyBestOnMachine {
			w, _, ok := SelectWorkerScored(matching, counts, req.WorkerSelector, "", "", PlacementOpts{})
			if !ok {
				w = matching[0]
			}
			rd := evaluateRoutingPolicy(policy, RoutingInput{
				Stage:           stage,
				Ticket:          tkCtx,
				ProviderIndex:   idx,
				ActiveCounts:    activeCounts,
				MachineAccounts: h.workerAccounts(ctx, w.ID),
				MachineAgents:   w.Agents,
			})
			return StageRoutingResult{Decision: rd, WorkerID: w.ID}
		}

		// Evaluate fleet-wide first; if the selected entry can run on a matching worker,
		// pair it with that worker. Otherwise fall back to evaluating against each
		// matching worker's local accounts so OS/machine constraints are always respected.
		rd := evaluateRoutingPolicy(policy, RoutingInput{
			Stage:         stage,
			Ticket:        tkCtx,
			ProviderIndex: idx,
			ActiveCounts:  activeCounts,
		})
		if rd.WaitForReset {
			return StageRoutingResult{Decision: rd}
		}
		if rd.Selected.Agent != "" || rd.Selected.AccountID != "" {
			popts := h.withAccounts(ctx, PlacementOpts{}, rd.Selected.Agent, rd.Selected.AccountID, true)
			if w, _, ok := SelectWorkerScored(matching, counts, req.WorkerSelector, rd.Selected.Agent, "", popts); ok {
				if h.checkAccountLoggedIn(ctx, w.ID, rd.Selected.Agent, rd.Selected.AccountID) == nil {
					return StageRoutingResult{Decision: rd, WorkerID: w.ID}
				}
			}
		}
		var firstWait *StageRoutingResult
		for _, w := range matching {
			local := evaluateRoutingPolicy(policy, RoutingInput{
				Stage:           stage,
				Ticket:          tkCtx,
				ProviderIndex:   idx,
				ActiveCounts:    activeCounts,
				MachineAccounts: h.workerAccounts(ctx, w.ID),
				MachineAgents:   w.Agents,
			})
			if local.Selected.Agent != "" || local.Selected.AccountID != "" {
				return StageRoutingResult{Decision: local, WorkerID: w.ID}
			}
			if local.WaitForReset && firstWait == nil {
				cp := StageRoutingResult{Decision: local, WorkerID: w.ID}
				firstWait = &cp
			}
		}
		if firstWait != nil {
			return *firstWait
		}
		return StageRoutingResult{
			Decision: RoutingDecision{
				Matched:      true,
				Stage:        stage,
				RuleName:     rule.Name,
				RuleIndex:    ruleIdx,
				Strategy:     rule.Strategy,
				OnExhaustion: rule.OnExhaustion,
				Reason:       "no eligible routing entry available on workers matching machine/OS constraints",
			},
		}
	}

	rd := evaluateRoutingPolicy(policy, RoutingInput{
		Stage:         stage,
		Ticket:        tkCtx,
		ProviderIndex: idx,
		ActiveCounts:  activeCounts,
	})
	return StageRoutingResult{Decision: rd}
}

// ResolveVerifyRouting resolves the effective "verify" stage routing policy,
// honoring explicit OS/machine constraints on sel (and inheriting ticket placement
// hints when tk is provided and sel does not override them) (SYR-GAQXS).
func (h *Hub) ResolveVerifyRouting(ctx context.Context, projectID string, tk *store.Ticket, sel WorkerSelector) StageRoutingResult {
	if tk != nil {
		if projectID == "" {
			projectID = tk.ProjectID
		}
		hintSel := h.ticketWorkerSelector(ctx, *tk)
		if sel.WorkerID == "" && sel.Name == "" {
			sel.WorkerID = hintSel.WorkerID
			sel.Name = hintSel.Name
		}
		if sel.OS == "" {
			sel.OS = hintSel.OS
		}
		if sel.Arch == "" {
			sel.Arch = hintSel.Arch
		}
		if !sel.GPU && hintSel.GPU {
			sel.GPU = true
		}
		if sel.MinRAMMB == 0 {
			sel.MinRAMMB = hintSel.MinRAMMB
		}
		if len(sel.RequiredTools) == 0 && len(hintSel.RequiredTools) > 0 {
			sel.RequiredTools = hintSel.RequiredTools
		}
	}
	return h.ResolveStageRouting(ctx, StageRoutingRequest{
		Stage:          store.RoutingStageVerify,
		ProjectID:      projectID,
		Ticket:         tk,
		WorkerSelector: sel,
	})
}

// applyChatStageRouting consults the effective RoutingPolicy for orchestrator
// chats (stage="orchestrate") and plan/verify-stage chats (stage="plan"|"verify")
// when the caller did not explicitly pin agent, account, or model (SYR-GAQXS).
func (h *Hub) applyChatStageRouting(ctx context.Context, cs *store.ChatSession) {
	if h == nil || cs == nil {
		return
	}
	if strings.TrimSpace(cs.Agent) != "" || strings.TrimSpace(cs.AccountID) != "" || strings.TrimSpace(cs.Model) != "" {
		return
	}
	var tk *store.Ticket
	if cs.TicketID != "" && h.store != nil {
		if loaded, err := h.store.GetTicket(ctx, cs.TicketID); err == nil {
			tk = &loaded
		}
	}
	stage := ""
	switch {
	case cs.FleetTools:
		stage = store.RoutingStageOrchestrate
	case strings.EqualFold(strings.TrimSpace(cs.ApprovalMode), protocol.ApprovalModePlan):
		stage = store.RoutingStagePlan
	case tk != nil:
		if ts := ticketRoutingStage(*tk); ts == store.RoutingStagePlan || ts == store.RoutingStageVerify {
			stage = ts
		}
	}
	if stage == "" {
		return
	}
	res := h.ResolveStageRouting(ctx, StageRoutingRequest{
		Stage:          stage,
		ProjectID:      cs.ProjectID,
		Ticket:         tk,
		TargetWorkerID: cs.WorkerID,
	})
	if !res.Decision.Matched || res.Decision.WaitForReset {
		return
	}
	if res.Decision.Selected.Agent == "" && res.Decision.Selected.AccountID == "" {
		return
	}
	cs.Agent = res.Decision.Selected.Agent
	cs.AccountID = res.Decision.Selected.AccountID
	if cs.Model == "" {
		cs.Model = res.Decision.Selected.Model
	}
	if cs.Effort == "" {
		cs.Effort = res.Decision.Selected.Effort
	}
}

// --- REST API: GET/PUT /api/autopilot/routing ---------------------------------

type autopilotRoutingResponse struct {
	ProjectID string               `json:"project_id,omitempty"`
	Fleet     *store.RoutingPolicy `json:"fleet,omitzero"`
	Project   *store.RoutingPolicy `json:"project,omitzero"`
	Effective *store.RoutingPolicy `json:"effective,omitzero"`
}

func (s *Server) handleGetAutopilotRouting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	fleet := s.hub.fleetRoutingPolicy(ctx)
	projectRef := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if projectRef == "" {
		writeJSON(w, http.StatusOK, autopilotRoutingResponse{
			Fleet:     fleet,
			Effective: fleet,
		})
		return
	}
	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		writeWorkError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, autopilotRoutingResponse{
		ProjectID: proj.ID,
		Fleet:     fleet,
		Project:   proj.RoutingPolicy,
		Effective: mergeRoutingPolicies(fleet, proj.RoutingPolicy),
	})
}

func (s *Server) handlePutAutopilotRouting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var policy store.RoutingPolicy
	if !decodeJSON(w, r, &policy) {
		return
	}
	if err := store.ValidateRoutingPolicy(&policy); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid routing_policy: " + err.Error()})
		return
	}
	normalized := store.NormalizeRoutingPolicy(&policy)
	projectRef := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if projectRef == "" {
		var raw string
		if normalized != nil {
			b, err := json.Marshal(normalized)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			raw = string(b)
		}
		if err := s.store.SetSettings(ctx, map[string]string{routingPolicySetting: raw}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		recordSettingsAudit(ctx, s.hub, map[string]string{routingPolicySetting: raw})
		if !s.hub.fleetPaused(ctx) {
			s.hub.kickScheduler()
		}
		writeJSON(w, http.StatusOK, autopilotRoutingResponse{
			Fleet:     normalized,
			Effective: normalized,
		})
		return
	}

	if id, err := s.store.ResolveID(ctx, ids.Project, projectRef); err == nil {
		projectRef = id
	}
	proj, err := s.store.GetProject(ctx, projectRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
			return
		}
		writeWorkError(w, err)
		return
	}
	proj.RoutingPolicy = normalized
	if err := s.store.UpdateProject(ctx, proj); err != nil {
		writeWorkError(w, err)
		return
	}
	s.hub.broadcastFleetUpdate("project", proj)
	if !s.hub.fleetPaused(ctx) {
		s.hub.kickScheduler()
	}
	fleet := s.hub.fleetRoutingPolicy(ctx)
	writeJSON(w, http.StatusOK, autopilotRoutingResponse{
		ProjectID: proj.ID,
		Fleet:     fleet,
		Project:   proj.RoutingPolicy,
		Effective: mergeRoutingPolicies(fleet, proj.RoutingPolicy),
	})
}
