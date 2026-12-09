package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Configurable failure recovery ladders for issue runs (SYR-8D5WZ, generalizing SYR-DNFEV).
//
// Each failure category maps to an ordered ladder of RecoverySteps:
//   - retry_same (max_attempts N): requeue on the same/any eligible machine
//   - switch_model_or_agent: requeue so placement/routing selects an alternative model/account
//   - migrate_machine: require a larger machine class (more RAM; more free disk for disk_full);
//     if no larger machine is connected, fall through to the next step in the ladder
//   - escalate_to_decisions: move the issue to awaiting_decision for human review
//   - give_up: mark the issue failed
//
// A guardrails shed (memory_pressure_shed, host_memory_full) is never a failure of the work:
// handleIssueShed requeues it separately and it never consumes ladder steps.

const (
	retryLimitSetting     = "retry_limit"
	defaultRetryLimit     = 2
	maxRetryLimitValue    = 10
	recoveryPolicySetting = "recovery_policy"
)

func fleetRecoveryPolicyFromMap(saved map[string]string) *store.RecoveryPolicy {
	raw := strings.TrimSpace(saved[recoveryPolicySetting])
	if raw == "" {
		return nil
	}
	var p store.RecoveryPolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	return store.NormalizeRecoveryPolicy(&p)
}

func (h *Hub) fleetRecoveryPolicy(ctx context.Context) *store.RecoveryPolicy {
	if h == nil || h.store == nil {
		return nil
	}
	saved, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return nil
	}
	return fleetRecoveryPolicyFromMap(saved)
}

// mergeRecoveryPolicies overlays fleet and project recovery ladders onto
// store.DefaultRecoveryPolicy(). Any category configured at a more specific scope
// replaces that category's ladder; unspecified categories inherit from the parent scope.
func mergeRecoveryPolicies(fleet, project *store.RecoveryPolicy) *store.RecoveryPolicy {
	def := store.DefaultRecoveryPolicy()
	merged := make(map[protocol.ErrorKind][]store.RecoveryStep, len(def.Ladders))
	for cat, steps := range def.Ladders {
		cp := make([]store.RecoveryStep, len(steps))
		copy(cp, steps)
		merged[cat] = cp
	}
	if fleet = store.NormalizeRecoveryPolicy(fleet); fleet != nil {
		for cat, steps := range fleet.Ladders {
			if len(steps) > 0 {
				cp := make([]store.RecoveryStep, len(steps))
				copy(cp, steps)
				merged[cat] = cp
			}
		}
	}
	if project = store.NormalizeRecoveryPolicy(project); project != nil {
		for cat, steps := range project.Ladders {
			if len(steps) > 0 {
				cp := make([]store.RecoveryStep, len(steps))
				copy(cp, steps)
				merged[cat] = cp
			}
		}
	}
	return &store.RecoveryPolicy{Ladders: merged}
}

func (h *Hub) effectiveRecoveryPolicy(ctx context.Context, projectID string) *store.RecoveryPolicy {
	fleet := h.fleetRecoveryPolicy(ctx)
	if h == nil || h.store == nil || strings.TrimSpace(projectID) == "" {
		return mergeRecoveryPolicies(fleet, nil)
	}
	proj, err := h.store.GetProject(ctx, projectID)
	if err != nil {
		return mergeRecoveryPolicies(fleet, nil)
	}
	return mergeRecoveryPolicies(fleet, proj.RecoveryPolicy)
}

func recoveryStepBudget(s store.RecoveryStep) int {
	switch s.Action {
	case store.RecoveryActionRetrySame, store.RecoveryActionSwitchModelOrAgent, store.RecoveryActionMigrateMachine:
		if s.MaxAttempts > 0 {
			return min(s.MaxAttempts, store.MaxRecoveryStepAttempts)
		}
		return 1
	default:
		return 1
	}
}

func isShedCategory(category protocol.ErrorKind) bool {
	return category == protocol.ErrKindMemoryPressureShed || category == protocol.FailureHostMemoryFull
}

// evaluateRecoveryLadder walks policy's ladder for category at failureIndex (0-based
// count of prior failed attempts in this category). Returns the matched step, the
// 1-based attempt within that step, the step's index in the ladder, and whether a
// step was matched (false means the ladder is exhausted -> give_up).
func evaluateRecoveryLadder(policy *store.RecoveryPolicy, category protocol.ErrorKind, failureIndex int) (store.RecoveryStep, int, int, bool) {
	if isShedCategory(category) {
		return store.RecoveryStep{Action: store.RecoveryActionGiveUp}, 0, -1, false
	}
	if policy == nil {
		policy = store.DefaultRecoveryPolicy()
	}
	ladder := policy.Ladders[category]
	if len(ladder) == 0 {
		return store.RecoveryStep{Action: store.RecoveryActionGiveUp}, 0, -1, false
	}
	remaining := max(failureIndex, 0)
	for i, step := range ladder {
		budget := recoveryStepBudget(step)
		if remaining < budget {
			return step, remaining + 1, i, true
		}
		remaining -= budget
	}
	return store.RecoveryStep{Action: store.RecoveryActionGiveUp}, 0, len(ladder), false
}

// retryLimit is the retry_limit setting (0-10).
func (h *Hub) retryLimit(ctx context.Context) int {
	saved, _ := h.store.GetAllSettings(ctx)
	if v, err := strconv.Atoi(strings.TrimSpace(saved[retryLimitSetting])); err == nil && v >= 0 {
		return min(v, maxRetryLimitValue)
	}
	return defaultRetryLimit
}

// categoryFailuresCount counts failed attempts in attempts that match category,
// never counting guardrails sheds.
func categoryFailuresCount(attempts []store.Attempt, category protocol.ErrorKind) int {
	if isShedCategory(category) {
		return 0
	}
	n := 0
	for _, a := range attempts {
		if a.Status == store.AttemptFailed && a.FailureCategory == category {
			n++
		}
	}
	return n
}

func ladderHasAction(policy *store.RecoveryPolicy, category protocol.ErrorKind, action string) bool {
	if policy == nil {
		policy = store.DefaultRecoveryPolicy()
	}
	for _, step := range policy.Ladders[category] {
		if step.Action == action {
			return true
		}
	}
	return false
}

// lastMigrateFailure returns the most recent failed attempt whose category's recovery
// ladder includes migrate_machine.
func lastMigrateFailure(attempts []store.Attempt, policy *store.RecoveryPolicy) (store.Attempt, bool) {
	var last store.Attempt
	found := false
	for _, a := range attempts {
		if a.Status != store.AttemptFailed || isShedCategory(a.FailureCategory) {
			continue
		}
		if !ladderHasAction(policy, a.FailureCategory, store.RecoveryActionMigrateMachine) {
			continue
		}
		if !found || a.Attempt >= last.Attempt {
			last, found = a, true
		}
	}
	return last, found
}

// excludedAgentsModelsForSwitch checks whether the issue's most recent non-shed
// failed attempt triggered switch_model_or_agent in policy. If so, it returns all
// previously failed (agent, model) pairs from the issue's non-shed failed attempts
// so routing can deterministically skip them on the next dispatch.
func excludedAgentsModelsForSwitch(attempts []store.Attempt, policy *store.RecoveryPolicy) []store.RoutingEntry {
	var last store.Attempt
	found := false
	for _, a := range attempts {
		if a.Status != store.AttemptFailed || isShedCategory(a.FailureCategory) {
			continue
		}
		if !found || a.Attempt >= last.Attempt {
			last, found = a, true
		}
	}
	if !found {
		return nil
	}
	cat := last.FailureCategory
	count := categoryFailuresCount(attempts, cat)
	prior := max(count-1, 0)
	step, _, _, ok := evaluateRecoveryLadder(policy, cat, prior)
	if !ok || step.Action != store.RecoveryActionSwitchModelOrAgent {
		return nil
	}

	seen := make(map[string]struct{}, len(attempts))
	out := make([]store.RoutingEntry, 0, len(attempts))
	for _, a := range attempts {
		if a.Status != store.AttemptFailed || isShedCategory(a.FailureCategory) {
			continue
		}
		agent := strings.TrimSpace(a.Agent)
		if agent == "" {
			continue
		}
		if canon, ok := canonicalAgent(agent); ok {
			agent = canon
		} else {
			agent = strings.ToLower(agent)
		}
		model := strings.TrimSpace(a.Model)
		key := agent + "\x00" + strings.ToLower(model)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, store.RoutingEntry{
			Agent: agent,
			Model: model,
		})
	}
	return out
}

func (h *Hub) switchExcludedEntries(ctx context.Context, issueID string, policy *store.RecoveryPolicy) []store.RoutingEntry {
	if h == nil || h.store == nil || strings.TrimSpace(issueID) == "" {
		return nil
	}
	attempts, err := h.store.ListAttempts(ctx, issueID, "")
	if err != nil || len(attempts) == 0 {
		return nil
	}
	return excludedAgentsModelsForSwitch(attempts, policy)
}

func workerFacts(w store.Worker) protocol.MachineFacts {
	var f protocol.MachineFacts
	if w.FactsJSON != "" {
		_ = json.Unmarshal([]byte(w.FactsJSON), &f, protocol.JSONOptions)
	}
	return f
}

// largerClass raises sel so the issue's next run needs more than the machine its last
// migrate_machine failure ran on: more RAM (and more free disk after disk_full).
func (h *Hub) largerClass(ctx context.Context, tk store.Issue, sel *WorkerSelector) {
	attempts, err := h.store.ListAttempts(ctx, tk.ID, "")
	if err != nil {
		return
	}
	policy := h.effectiveRecoveryPolicy(ctx, tk.ProjectID)
	a, ok := lastMigrateFailure(attempts, policy)
	if !ok || a.WorkerID == "" {
		return
	}
	w, err := h.store.GetWorker(ctx, a.WorkerID)
	if err != nil {
		return
	}
	f := workerFacts(w)
	if f.RAMTotalMB > 0 && sel.MinRAMMB <= f.RAMTotalMB {
		sel.MinRAMMB = f.RAMTotalMB + 1
	}
	if a.FailureCategory == protocol.ErrKindDiskFull && f.DiskFreeGB > 0 && sel.MinDiskFreeGB <= f.DiskFreeGB {
		sel.MinDiskFreeGB = f.DiskFreeGB + 1
	}
}

// largerMachineExists reports whether a known machine could take the issue's next run
// under the raised selector: the scheduler's own match (OS, arch, tools, pins, container,
// RAM and disk), so an issue is never requeued for a machine that can't run it and left
// in ready forever. A matching machine that is offline counts: the issue waits in ready
// for it to come back.
func (h *Hub) largerMachineExists(ctx context.Context, sel WorkerSelector) bool {
	workers, err := h.store.ListWorkers(ctx)
	if err != nil {
		return false
	}
	for _, w := range workers {
		w.Status = store.WorkerOnline
		if selectorMismatch(w, sel, "", "") == "" {
			return true
		}
	}
	return false
}

// retryOutcome decides where a failed issue run goes: ready (requeue), awaiting_decision,
// or failed, along with a human-readable summary note, by walking the effective RecoveryPolicy
// ladder for tk's project and failure category.
func (h *Hub) retryOutcome(ctx context.Context, tk store.Issue, category protocol.ErrorKind) (string, string) {
	cat := category
	if isShedCategory(cat) {
		return store.IssueStatusFailed, ""
	}
	attempts, _ := h.store.ListAttempts(ctx, tk.ID, "")
	policy := h.effectiveRecoveryPolicy(ctx, tk.ProjectID)
	// The attempt that just failed is already recorded; prior failures determine our ladder offset.
	count := categoryFailuresCount(attempts, cat)
	prior := max(count-1, 0)
	_, stepAttempt, stepIdx, ok := evaluateRecoveryLadder(policy, cat, prior)
	if !ok {
		return store.IssueStatusFailed, fmt.Sprintf("Failed with %s after exhausting recovery ladder.", cat)
	}

	ladder := policy.Ladders[cat]
	noLargerNote := ""
	for i := stepIdx; i < len(ladder); i++ {
		cur := ladder[i]
		att := stepAttempt
		if i > stepIdx {
			att = 1
		}
		switch cur.Action {
		case store.RecoveryActionRetrySame:
			budget := recoveryStepBudget(cur)
			return store.IssueStatusReady, fmt.Sprintf("Retrying (%d of %d) after %s.", att, budget, cat)
		case store.RecoveryActionSwitchModelOrAgent:
			return store.IssueStatusReady, fmt.Sprintf("Switching model/agent and retrying after %s.", cat)
		case store.RecoveryActionMigrateMachine:
			sel := h.issueWorkerSelector(ctx, tk)
			if h.largerMachineExists(ctx, sel) {
				return store.IssueStatusReady, fmt.Sprintf("Retrying on a larger machine after %s.", cat)
			}
			// No larger machine exists: fall through to the next step in the ladder.
			noLargerNote = fmt.Sprintf("It failed with %s and no machine that can run it is larger than the one it ran on.", cat)
		case store.RecoveryActionEscalateToDecisions:
			if noLargerNote != "" {
				return store.IssueStatusAwaitingDecision, noLargerNote
			}
			return store.IssueStatusAwaitingDecision, fmt.Sprintf("It failed with %s: escalated to Decisions.", cat)
		case store.RecoveryActionGiveUp:
			if noLargerNote != "" {
				return store.IssueStatusFailed, noLargerNote
			}
			return store.IssueStatusFailed, fmt.Sprintf("Failed with %s (recovery policy: give up).", cat)
		}
	}

	if noLargerNote != "" {
		return store.IssueStatusAwaitingDecision, noLargerNote
	}
	return store.IssueStatusFailed, fmt.Sprintf("Failed with %s after exhausting recovery ladder.", cat)
}
