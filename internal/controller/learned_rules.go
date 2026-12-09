package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/routing"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Learned placement rules (SYR-KX2YR). When an attempt that a migration started
// (cause migration) succeeds and the attempt it continues failed with a classified
// failure, the hub writes a rule for the work key: prefer where it succeeded.
//
//   - Out of memory (oom, memory_pressure_shed): prefer the class "<os>/<arch>/<N>g+",
//     the target's os and arch with its RAM tier or larger, when that tier is above
//     the source's. The class says RAM, so a class rule covers every machine as big;
//     when the target's tier is not larger (the move helped for another reason), the
//     rule prefers the target machine.
//   - disk_full, timeout, missing_tool: prefer the target machine. A class says
//     nothing about disk, CPU or tools, so only the machine is evidence.
//
// The rule's evidence is a store.LearnedEvidence (both attempt ids, the category,
// source and target machines and classes). It lapses after learnedRuleTTL. One rule
// per work key and failure category: the same rule learned again is not written twice;
// a different target for the same category replaces the old rule. A classified
// failure of the work key on a machine a learned rule prefers ends that rule at once:
// the rule rests on one success, and one contrary run cancels it.

// learnedRuleTTL is how long a learned rule lasts (its review date).
var learnedRuleTTL = 30 * 24 * time.Hour

// learnedFrom names the hub as the author of learned rules.
const learnedFrom = "the hub (learned from a migration)"

// learnableFailure reports whether category is a classified failure a machine
// change can fix, and whether it points at RAM.
func learnableFailure(category protocol.ErrorKind) (ok, ram bool) {
	switch category {
	case protocol.ErrKindOOM, protocol.ErrKindMemoryPressureShed:
		return true, true
	case protocol.ErrKindDiskFull, protocol.ErrKindTimeout, protocol.ErrKindMissingTool:
		return true, false
	case protocol.ErrKindAuth, protocol.ErrKindUsageLimit, protocol.ErrKindRateLimit, protocol.ErrKindExit,
		protocol.ErrKindNotFound, protocol.ErrKindModel, protocol.ErrKindProtocol, protocol.ErrKindOther,
		protocol.ErrKindVerify, protocol.ErrKindAgentError, protocol.ErrKindCanceled, protocol.ErrKindLost,
		protocol.ErrKindConflict, protocol.ErrKindStalled, protocol.ErrKindMigration, protocol.ErrKindPrepare,
		protocol.FailureHostMemoryFull:
	}
	return false, false
}

func attemptSucceeded(a store.Attempt) bool {
	return a.Status == store.AttemptCompleted || a.Status == store.AttemptReview
}

// learnedEvidence decodes a learned rule's evidence (false when r is not learned or
// its evidence is not a store.LearnedEvidence).
func learnedEvidence(r store.PlacementRule) (store.LearnedEvidence, bool) {
	var ev store.LearnedEvidence
	if r.Provenance != store.RuleProvenanceLearned || !strings.HasPrefix(strings.TrimSpace(r.Evidence), "{") {
		return ev, false
	}
	if json.Unmarshal([]byte(r.Evidence), &ev, protocol.JSONOptions) != nil || ev.FailureCategory == "" {
		return ev, false
	}
	return ev, true
}

// learnFromAttempt runs when attempt a has ended and been stamped with its work key
// and class: it writes a learned rule after a successful migration, or ends the
// learned rules a classified failure contradicts.
func (h *Hub) learnFromAttempt(ctx context.Context, a store.Attempt, workKey, class string) {
	if h.store == nil || workKey == "" {
		return
	}
	switch {
	case attemptSucceeded(a) && a.Cause == store.AttemptCauseMigration && a.PrevAttemptID != "":
		h.learnPlacementRule(ctx, a, workKey, class)
	case a.Status == store.AttemptFailed:
		if ok, _ := learnableFailure(a.FailureCategory); ok {
			h.weakenLearnedRules(ctx, a, workKey)
		}
	}
}

// migrationOrigin is the classified failure a migrated attempt continues: its previous
// attempt, past any failed migrations in between.
func (h *Hub) migrationOrigin(ctx context.Context, a store.Attempt) (store.Attempt, bool) {
	id := a.PrevAttemptID
	for range 8 {
		prev, err := h.store.GetAttempt(ctx, id)
		if err != nil || prev.Status != store.AttemptFailed {
			return store.Attempt{}, false
		}
		if prev.FailureCategory == protocol.ErrKindMigration && prev.PrevAttemptID != "" {
			id = prev.PrevAttemptID
			continue
		}
		ok, _ := learnableFailure(prev.FailureCategory)
		return prev, ok
	}
	return store.Attempt{}, false
}

// learnedTarget is the rule target for a failure of category that moved from source
// (class sc) to target (class tc).
func learnedTarget(category protocol.ErrorKind, target, sc, tc string) (kind, value string) {
	if _, ram := learnableFailure(category); ram {
		ts, ss := strings.Split(tc, "/"), strings.Split(sc, "/")
		if len(ts) >= 3 {
			have, ok := routing.RAMTierGB(ts[2])
			had, okSrc := 0, false
			if len(ss) >= 3 {
				had, okSrc = routing.RAMTierGB(ss[2])
			}
			// Unknown source RAM: the target's tier is still the evidence.
			if ok && (!okSrc || have > had) {
				return store.RuleTargetClass, strings.Join(ts[:3], "/") + "+"
			}
		}
	}
	return store.RuleTargetMachine, target
}

// learnPlacementRule writes the rule a successful migrated attempt a teaches.
func (h *Hub) learnPlacementRule(ctx context.Context, a store.Attempt, workKey, class string) {
	prev, ok := h.migrationOrigin(ctx, a)
	if !ok || prev.WorkerID == "" || a.WorkerID == "" || prev.WorkerID == a.WorkerID {
		return
	}
	key := cmp.Or(prev.WorkKey, workKey)
	srcClass := cmp.Or(prev.MachineClass, h.machineClassFor(ctx, prev.WorkerID))
	kind, target := learnedTarget(prev.FailureCategory, a.WorkerID, srcClass, class)

	rules, err := h.store.ListPlacementRules(ctx, h.directiveClock())
	if err != nil {
		return
	}
	for _, r := range rules {
		ev, learned := learnedEvidence(r)
		if !learned || r.ScopeKind != store.RuleScopeWorkKey || r.ScopeValue != key || ev.FailureCategory != prev.FailureCategory {
			continue
		}
		if r.Effect == store.RuleEffectPrefer && r.TargetKind == kind && r.Target == target {
			return // already learned
		}
		// Newer evidence for the same failure replaces the older rule.
		h.endLearnedRule(ctx, r, "replaced by a rule learned from attempt "+a.ID)
	}

	now := h.directiveClock().UTC()
	exp := now.Add(learnedRuleTTL)
	srcName, dstName := h.workerLabel(ctx, prev.WorkerID), h.workerLabel(ctx, a.WorkerID)
	ev := store.LearnedEvidence{
		Summary: fmt.Sprintf("%s failed with %s on %s (attempt %s), then succeeded on %s after a migration (attempt %s)",
			key, prev.FailureCategory, srcName, prev.ID, dstName, a.ID),
		WorkKey: key, FailureCategory: prev.FailureCategory, FailedAttemptID: prev.ID, SucceededAttemptID: a.ID,
		SourceMachine: prev.WorkerID, SourceClass: srcClass, TargetMachine: a.WorkerID, TargetClass: class, ReviewBy: exp,
	}
	raw, err := json.Marshal(ev, protocol.JSONOptions)
	if err != nil {
		return
	}
	rule, err := h.store.CreatePlacementRule(ctx, store.PlacementRule{
		ScopeKind: store.RuleScopeWorkKey, ScopeValue: key, Effect: store.RuleEffectPrefer, TargetKind: kind, Target: target,
		Provenance: store.RuleProvenanceLearned, Evidence: string(raw), CreatedBy: learnedFrom, CreatedAt: now, ExpiresAt: &exp,
	})
	if err != nil {
		h.logger.Warn("learned placement rule not stored", "work_key", key, "err", err)
		return
	}
	h.recordAudit(cause.With(ctx, cause.Scheduler), store.AuditEvent{Action: AuditPlacementRuleCreate, WorkerID: a.WorkerID, TaskID: a.TaskID,
		Message: textutil.Clip(fmt.Sprintf("Learned placement rule %s: prefer %s %s for work key %s until %s: %s", rule.ID, kind, target, key,
			exp.Format(time.DateOnly), ev.Summary), 500),
	})
	h.kickScheduler()
}

// weakenLearnedRules ends the learned rules for workKey that prefer the machine
// failed attempt a ran on.
func (h *Hub) weakenLearnedRules(ctx context.Context, a store.Attempt, workKey string) {
	if a.WorkerID == "" {
		return
	}
	rules, err := h.store.ListPlacementRules(ctx, h.directiveClock())
	if err != nil {
		return
	}
	var w *store.Worker
	sc := placementScope{WorkKey: workKey}
	for _, r := range rules {
		if r.Provenance != store.RuleProvenanceLearned || r.Effect != store.RuleEffectPrefer || !ruleApplies(r, sc) {
			continue
		}
		if w == nil {
			got, err := h.store.GetWorker(ctx, a.WorkerID)
			if err != nil {
				return
			}
			w = &got
		}
		if routing.RuleTargets(r, *w, func(w store.Worker) string { return h.machineClassFor(ctx, w.ID) }) {
			h.endLearnedRule(ctx, r, fmt.Sprintf("%s failed with %s on %s (attempt %s)", workKey, a.FailureCategory, w.Name, a.ID))
		}
	}
}

// endLearnedRule ends rule r and audits why.
func (h *Hub) endLearnedRule(ctx context.Context, r store.PlacementRule, why string) {
	if err := h.store.EndPlacementRule(ctx, r.ID, h.directiveClock().UTC()); err != nil {
		return
	}
	h.recordAudit(cause.With(ctx, cause.Scheduler), store.AuditEvent{Action: AuditPlacementRuleEnd,
		Message: textutil.Clip(fmt.Sprintf("Ended learned placement rule %s (prefer %s %s for %s): %s", r.ID, r.TargetKind, r.Target, r.ScopeValue, why), 500)})
	h.kickScheduler()
}
