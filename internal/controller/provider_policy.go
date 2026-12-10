package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// AuditPlacementSubstitute records that placement ran work on a different agent
// than the one requested.
const AuditPlacementSubstitute = "placement.substitute"

func providerAgentLabel(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "grok":
		return "Grok"
	case "agy":
		return "Antigravity"
	case "copilot":
		return "Copilot"
	case "muse":
		return "Muse"
	case "opencode":
		return "OpenCode"
	case "kiro":
		return "Kiro"
	case "pi":
		return "Pi"
	case "mock":
		return "Mock"
	default:
		name = strings.TrimSpace(name)
		if name == "" {
			return "Agent"
		}
		return name
	}
}

func (h *Hub) loadProviderIndex(ctx context.Context) (routing.ProviderIndex, error) {
	idx := routing.ProviderIndex{
		Now:      h.directiveClock(),
		Agents:   map[string]store.Directive{},
		Accounts: map[string]store.Directive{},
	}
	if h == nil || h.store == nil {
		return idx, nil
	}
	list, err := h.store.ListDirectives(ctx, store.DirectiveFilter{
		Kind: store.DirectiveProviderDisable, ActiveOnly: true, Now: idx.Now, Limit: 1000,
	})
	if err != nil {
		return idx, err
	}
	for _, d := range list {
		if !d.ActiveAt(idx.Now) {
			continue
		}
		if d.Params.Scope == store.DirectiveScopeAccount {
			idx.Accounts[d.Target] = routing.PreferDirective(idx.Accounts[d.Target], d)
			continue
		}
		key := strings.ToLower(d.Target)
		idx.Agents[key] = routing.PreferDirective(idx.Agents[key], d)
	}
	// An agent a person set aside is out of the roster: nothing is placed on it.
	for _, agent := range h.subscriptions.InactiveAgents(ctx) {
		if _, exists := idx.Agents[agent]; !exists {
			idx.Agents[agent] = store.Directive{
				Kind:       store.DirectiveProviderDisable,
				Target:     agent,
				Provenance: store.ProvenanceUser,
				Reason:     "set aside in Agents",
				Params:     store.DirectiveParams{Scope: store.DirectiveScopeAgent},
			}
		}
	}
	for _, a := range h.subscriptions.FleetAccounts(ctx) {
		idx.Reported = append(idx.Reported, a)
		if _, exists := idx.Accounts[a.ID]; exists {
			continue
		}
		u, exhausted := a.ExhaustedWindow(idx.Now)
		if !exhausted {
			continue
		}
		// Prepaid / BYOK credits have no auto-reset timer (ResetsAt == nil) and stay
		// latched until cleared; subscription windows expire at ResetsAt.
		if u.ResetsAt == nil && u.Window != protocol.RateLimitWindowCredits {
			continue
		}
		var untilPtr *time.Time
		reason := "usage window exhausted"
		if u.ResetsAt != nil {
			if !u.ResetsAt.After(idx.Now) {
				continue
			}
			until := u.ResetsAt.UTC()
			untilPtr = &until
		} else {
			reason = "API credits exhausted"
		}
		idx.Accounts[a.ID] = store.Directive{
			Kind:       store.DirectiveProviderDisable,
			Target:     a.ID,
			Until:      untilPtr,
			Provenance: store.ProvenanceSystem,
			Reason:     reason,
			Params:     store.DirectiveParams{Scope: store.DirectiveScopeAccount},
		}
	}
	if vps, vErr := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{}); vErr == nil && len(vps) > 0 {
		idx.Subscriptions = vps
		for _, vp := range vps {
			if vp.ID == "" {
				continue
			}
			if _, exists := idx.Accounts[vp.ID]; exists {
				continue
			}
			switch vp.Status {
			case protocol.SubscriptionStatusActive:
			case protocol.SubscriptionStatusCoolingDown:
				if vp.CooldownUntil != nil && vp.CooldownUntil.After(idx.Now) {
					until := vp.CooldownUntil.UTC()
					idx.Accounts[vp.ID] = store.Directive{
						Kind:       store.DirectiveProviderDisable,
						Target:     vp.ID,
						Until:      &until,
						Provenance: store.ProvenanceSystem,
						Reason:     textutil.FirstNonBlank(vp.CooldownReason, "subscription cooling down"),
						Params:     store.DirectiveParams{Scope: store.DirectiveScopeAccount},
					}
				}
			case protocol.SubscriptionStatusExpired, protocol.SubscriptionStatusDisabled:
				idx.Accounts[vp.ID] = store.Directive{
					Kind:       store.DirectiveProviderDisable,
					Target:     vp.ID,
					Provenance: store.ProvenanceSystem,
					Reason:     textutil.FirstNonBlank(vp.CooldownReason, "subscription "+string(vp.Status)),
					Params:     store.DirectiveParams{Scope: store.DirectiveScopeAccount},
				}
			}
		}
	}
	return idx, nil
}

func (h *Hub) decideProvider(ctx context.Context, agent, accountID string, pinned bool, workers []store.Worker) routing.ProviderDecision {
	idx, err := h.loadProviderIndex(ctx)
	if err != nil {
		h.logger.Warn("list provider directives failed", "err", err)
		return routing.ProviderDecision{Agent: strings.TrimSpace(agent), AccountID: strings.TrimSpace(accountID)}
	}
	return routing.DecideProvider(idx, agent, accountID, pinned, workers)
}

// filterProviderWorkers keeps machines that can run agent. An empty agent keeps
// machines that still have some agent placement has not disabled.
func filterProviderWorkers(workers []store.Worker, agent string, idx routing.ProviderIndex) []store.Worker {
	if agent == "shell" {
		return workers
	}
	out := make([]store.Worker, 0, len(workers))
	for _, w := range workers {
		if agent != "" {
			if slices.Contains(w.Agents, agent) && !idx.AgentBlocked(agent) {
				out = append(out, w)
			}
			continue
		}
		if pickAllowedAgent(w, idx) != "" || len(w.Agents) == 0 {
			out = append(out, w)
		}
	}
	return out
}

// pickAllowedAgent chooses an installed agent placement has not disabled: the first in
// the person's order of subscriptions (idx.Reported), then any other the machine has.
// Agents with non-exhausted accounts are preferred over usage-held agents.
func pickAllowedAgent(w store.Worker, idx routing.ProviderIndex) string {
	for _, allowHeld := range []bool{false, true} {
		allowed := func(a string) bool {
			if idx.AgentBlocked(a) {
				return false
			}
			if !allowHeld {
				if _, held := idx.AccountsHeld(a); held {
					return false
				}
			}
			return true
		}
		for _, acct := range idx.Reported {
			if slices.Contains(w.Agents, acct.Agent) && allowed(acct.Agent) {
				return acct.Agent
			}
		}
		for _, a := range w.Agents {
			if allowed(a) {
				return a
			}
		}
	}
	return ""
}

func (h *Hub) noteProviderSubstitution(ctx context.Context, taskID, issueID, note string) {
	note = strings.TrimSpace(note)
	if note == "" || h == nil {
		return
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action:   AuditPlacementSubstitute,
		TaskID:   taskID,
		Message:  note,
		MetaJSON: audit.Meta(map[string]any{"task_id": taskID, "issue_id": issueID, "substitution": note}),
	})
}

func (h *Hub) recordAttemptSubstitution(ctx context.Context, taskID, issueID, workerID, agent, accountID, note string, attemptN int) {
	if note == "" || taskID == "" {
		return
	}
	h.noteProviderSubstitution(ctx, taskID, issueID, note)
	if attemptN < 1 {
		attemptN = h.adHocAttemptNumber(ctx, taskID, 0)
	}
	h.beginAttempt(ctx, store.Attempt{
		IssueID:      issueID,
		TaskID:       taskID,
		Attempt:      attemptN,
		WorkerID:     workerID,
		AccountID:    accountID,
		Agent:        agent,
		Substitution: note,
	})
}

// providerWaitPhrases names pinned ready issues whose agent is disabled and
// has no usable fallback: "waiting: codex disabled until 14:00".
func (h *Hub) providerWaitPhrases(ctx context.Context, loc *time.Location) []string {
	if h == nil || h.store == nil {
		return nil
	}
	issues, err := h.store.ListIssues(ctx, store.IssueFilter{Status: store.IssueStatusReady, Limit: 200})
	if err != nil || len(issues) == 0 {
		return nil
	}
	idx, err := h.loadProviderIndex(ctx)
	if err != nil {
		return nil
	}
	workers := h.schedulingWorkers(ctx)
	routingCounts := h.activeRoutingCounts(ctx)
	seen := map[string]struct{}{}
	var out []string
	for _, tk := range issues {
		if tk.Status != store.IssueStatusReady {
			continue
		}
		agent := strings.TrimSpace(tk.Hints.Agent)
		if agent == "" && strings.TrimSpace(tk.Hints.Model) == "" {
			if policy := h.effectiveRoutingPolicy(ctx, tk.ProjectID); policy != nil {
				rd := routing.Evaluate(policy, routing.Input{
					Stage:         routing.IssueStage(tk),
					Issue:         h.routingIssueContext(ctx, tk, nil),
					ProviderIndex: idx,
					ActiveCounts:  routingCounts,
				})
				if rd.WaitForReset {
					name := "provider"
					if rd.BlockedEntry != nil {
						name = routing.EntryLabel(*rd.BlockedEntry, rd.BlockedEntry.Agent)
					}
					phrase := fmt.Sprintf("waiting: %s exhausted%s", name, directive.UntilClock(rd.ResetsAt, loc))
					if _, ok := seen[phrase]; !ok {
						seen[phrase] = struct{}{}
						out = append(out, phrase)
					}
				}
			}
			continue
		}
		dec := routing.DecideProvider(idx, agent, "", true, workers)
		if !dec.Wait {
			continue
		}
		name := dec.BlockedAgent
		if name == "" {
			name = agent
		}
		phrase := fmt.Sprintf("waiting: %s disabled%s", name, directive.UntilClock(dec.Until, loc))
		if _, ok := seen[phrase]; ok {
			continue
		}
		seen[phrase] = struct{}{}
		out = append(out, phrase)
	}
	return out
}

func (h *Hub) schedulingWorkers(ctx context.Context) []store.Worker {
	all, err := h.store.ListWorkers(ctx)
	if err != nil {
		return nil
	}
	out := make([]store.Worker, 0, len(all))
	for _, w := range all {
		if h.updates.AcceptsNewWork(w.ID) && !w.Drained {
			if h.agentUpdates != nil && len(w.Agents) > 0 {
				filtered := make([]string, 0, len(w.Agents))
				for _, a := range w.Agents {
					if !h.agentUpdates.Closed(w.ID, a) {
						filtered = append(filtered, a)
					}
				}
				w.Agents = filtered
			}
			out = append(out, w)
		}
	}
	return out
}

// applyProviderPlacement rewrites a preferred agent and account for one
// placement. pinned is true only when an issue hint names the agent.
func (h *Hub) applyProviderPlacement(ctx context.Context, agent, accountID string, pinned bool, workers []store.Worker) (routing.ProviderDecision, routing.ProviderIndex) {
	idx, err := h.loadProviderIndex(ctx)
	if err != nil {
		h.logger.Warn("list provider directives failed", "err", err)
		return routing.ProviderDecision{Agent: strings.TrimSpace(agent), AccountID: strings.TrimSpace(accountID)}, idx
	}
	return routing.DecideProvider(idx, agent, accountID, pinned, workers), idx
}

// retargetChat moves a chat off a disabled agent or account, whether the operator
// disabled it or Syre holds it back (a used-up usage window, a cooldown), and returns
// the substitution note. An account only Syre holds back, with no other usable account
// of its agent, stays in place: the prompt is still sent, with the exhausted-window
// warning. A non-empty blocked message means an operator disable left nothing eligible.
func (h *Hub) retargetChat(ctx context.Context, cs *store.ChatSession) (note, blocked string) {
	if cs == nil {
		return "", ""
	}
	agent := strings.TrimSpace(cs.Agent)
	accountID := strings.TrimSpace(cs.AccountID)
	if (agent == "" && accountID == "") || agent == "shell" {
		return "", ""
	}
	workers := h.schedulingWorkers(ctx)
	dec := h.decideProvider(ctx, agent, accountID, false, workers)
	if dec.Wait {
		return "", h.disabledChatMessage(dec)
	}
	if dec.Substitution != "" {
		agentChanged := !strings.EqualFold(dec.Agent, agent)
		cs.Agent = dec.Agent
		cs.AccountID = dec.AccountID
		if agentChanged {
			// A model/effort/session from the previous agent (e.g. gemini-4-neon on agy)
			// is invalid on the substituted agent (e.g. claude). Reset them so defaults
			// for the new agent are applied.
			cs.Model = ""
			cs.Effort = ""
			cs.AgentSessionID = ""
		}
		if cs.WorkerID != "" && !h.workerCanRun(ctx, cs.WorkerID, cs.Agent, cs.AccountID) {
			cs.WorkerID = ""
		}
		if agentChanged && cs.WorkerID != "" {
			if a, ok := h.lookupAccount(ctx, cs.WorkerID, cs.Agent, cs.AccountID); ok {
				applyAccountDefaults(cs, a)
			}
		}
		return dec.Substitution, ""
	}
	// Placement cleared the agent. An account that is still the one requested
	// stays put, so a logged-out account reports its own sign-in error.
	if dec.BlockedAgent != "" && dec.Agent == "" {
		if wid, a, ok := h.defaultAgentTarget(ctx); ok {
			from := agent
			if from == "" {
				from = accountID
			}
			if !strings.EqualFold(a.Agent, agent) {
				cs.Model = ""
				cs.Effort = ""
				cs.AgentSessionID = ""
			}
			cs.WorkerID = wid
			applyAccountDefaults(cs, a)
			return routing.SubstitutionNote(from, a.Agent, dec.Until), ""
		}
		return "", h.disabledChatMessage(dec)
	}
	return "", ""
}

func (h *Hub) disabledChatMessage(dec routing.ProviderDecision) string {
	name := providerAgentLabel(dec.BlockedAgent)
	if name == "Agent" && dec.BlockedAgent != "" {
		name = dec.BlockedAgent
	}
	return name + " is disabled" + directive.UntilClock(dec.Until, h.directiveClock().Location())
}

func (h *Hub) workerCanRun(ctx context.Context, workerID, agent, accountID string) bool {
	if workerID == "" {
		return false
	}
	if accountID != "" {
		if _, ok := h.lookupAccount(ctx, workerID, agent, accountID); ok {
			return true
		}
	}
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return false
	}
	return agent == "" || slices.Contains(w.Agents, agent)
}

// syncUsageDirectives creates, deduplicates and ends system provider.disable
// rows from a keeper's report of its subscriptions. An exhausted window with resets_at
// disables that account until the reset. A later report that is not exhausted
// ends the system directive early. User-created directives are left alone.
func (h *Hub) syncUsageDirectives(ctx context.Context, accounts []protocol.AgentAccount) {
	if h == nil || h.store == nil {
		return
	}
	ctx = cause.With(context.WithoutCancel(ctx), directive.Cause)
	now := h.directiveClock()
	list, err := h.store.ListDirectives(ctx, store.DirectiveFilter{
		Kind: store.DirectiveProviderDisable, ActiveOnly: true, Now: now, Limit: 1000,
	})
	if err != nil {
		h.logger.Warn("list usage directives failed", "err", err)
		return
	}
	byAccount := map[string][]store.Directive{}
	for _, d := range list {
		if d.Provenance != store.ProvenanceSystem || d.Params.Scope != store.DirectiveScopeAccount || !d.ActiveAt(now) {
			continue
		}
		byAccount[d.Target] = append(byAccount[d.Target], d)
	}
	for _, a := range accounts {
		if a.ID == "" {
			continue
		}
		u, exhausted := a.ExhaustedWindow(now)
		want := exhausted && u.ResetsAt != nil && u.ResetsAt.After(now)
		var keep *store.Directive
		for i := range byAccount[a.ID] {
			d := byAccount[a.ID][i]
			if want && keep == nil && d.Until != nil && d.Until.Unix() == u.ResetsAt.Unix() {
				keep = &byAccount[a.ID][i]
				continue
			}
			if _, err := h.directives.End(ctx, d.ID); err != nil {
				h.logger.Warn("end usage directive failed", "account_id", a.ID, "err", err)
			}
		}
		if !want || keep != nil {
			continue
		}
		until := u.ResetsAt.UTC()
		reason := "usage window exhausted"
		if u.Window != "" {
			reason = "usage window " + u.Window + " exhausted"
		}
		if _, err := h.directives.Create(ctx, directive.Input{
			Kind:   store.DirectiveProviderDisable,
			Target: a.ID,
			Until:  &until,
			Reason: reason,
			Params: store.DirectiveParams{Scope: store.DirectiveScopeAccount},
		}); err != nil {
			h.logger.Warn("create usage directive failed", "account_id", a.ID, "err", err)
		}
	}
}

// resolveProviderTarget classifies a provider.disable target. An explicit scope
// wins. A known agent name is agent-wide. An account id that is not an agent
// name is account-scoped.
func (h *Hub) resolveProviderTarget(ctx context.Context, target, scope string) (string, string, error) {
	target = strings.TrimSpace(target)
	scope = strings.ToLower(strings.TrimSpace(scope))
	if target == "" {
		return "", "", fmt.Errorf("target is required")
	}
	switch scope {
	case "", store.DirectiveScopeAgent, store.DirectiveScopeAccount:
	default:
		return "", "", fmt.Errorf("scope must be agent or account")
	}
	if scope == store.DirectiveScopeAccount {
		return target, store.DirectiveScopeAccount, nil
	}
	if canon, ok := protocol.CanonicalAgent(target); ok {
		return canon, store.DirectiveScopeAgent, nil
	}
	if scope == store.DirectiveScopeAgent {
		return strings.ToLower(target), store.DirectiveScopeAgent, nil
	}
	if h.accountIDKnown(ctx, target) {
		return target, store.DirectiveScopeAccount, nil
	}
	return strings.ToLower(target), store.DirectiveScopeAgent, nil
}

func (h *Hub) accountIDKnown(ctx context.Context, id string) bool {
	if h == nil || h.store == nil || id == "" {
		return false
	}
	p, err := h.store.GetSubscription(ctx, id)
	return err == nil && p.ID == id
}
