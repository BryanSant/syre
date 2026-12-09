package routing

import (
	"slices"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/placement"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// SelectWorker chooses the best online worker matching selector, cached machine
// facts/capabilities, agent availability, tags, and permission compatibility. It asks
// no placement gate: placement paths call SelectWorkerScored with one.
func SelectWorker(
	workers []store.Worker,
	activeCounts map[string]int,
	selector fleetapi.WorkerSelector,
	agent string,
	permMode protocol.PermissionMode,
) (store.Worker, bool) {
	w, _, ok := SelectWorkerScored(workers, activeCounts, selector, agent, permMode, PlacementOpts{})
	return w, ok
}

// LocalityScoreFn scores a worker's repo checkout locality for an issue.
// It returns (matchedRepos, hasAll, eligible): workers with eligible=false are skipped;
// otherwise higher hasAll and matchedRepos rank ahead of utilization and disk space.
type LocalityScoreFn func(w store.Worker) (matched int, hasAll bool, eligible bool)

// PlacementOpts feeds the placement scorer (SYR-YCQQ1): checkout locality, each
// machine's headroom, and the work (its expected peak, and a seed that makes the
// rotation of unknown work deterministic).
type PlacementOpts struct {
	Locality LocalityScoreFn
	Headroom func(w store.Worker) *capacity.Headroom
	Work     placement.Work
	// Rules are the placement rules for the work's scope (SYR-880CP); ClassOf gives a
	// machine's class for class targets.
	Rules   []store.PlacementRule
	ClassOf func(w store.Worker) string
	// Account picks the agent account the work would use on a machine (SYR-NCEHE):
	// "" when the agent has none there; why is set when every usable account is
	// exhausted (the machine is ruled out until a reset).
	Account func(w store.Worker) (accountID string, quota float64, known bool, why string)
	// Gate is the placement gate (the controller's placement_gate.go): may the work start
	// on the machine now (holds, machine policy, an explicit concurrency cap, admission).
	// A machine it refuses is ruled out with its reason; the ceiling (slots) it reports is
	// what the scorer weighs use against.
	Gate func(w store.Worker) (reason string, slots int)
	// EpicAffinity returns 0..1 when the machine is already running or recently hosted
	// a sibling issue of the same epic (SYR-RMP1P).
	EpicAffinity func(w store.Worker) float64
}

// RuleTargets reports whether rule r's target is machine w.
func RuleTargets(r store.PlacementRule, w store.Worker, class func(store.Worker) string) bool {
	t := strings.TrimSpace(r.Target)
	switch r.TargetKind {
	case store.RuleTargetMachine:
		return strings.EqualFold(w.ID, t) || strings.EqualFold(w.SID, t) || strings.EqualFold(w.Name, t)
	case store.RuleTargetClass:
		return class != nil && classMatches(class(w), t)
	}
	return false
}

// classMatches reports whether machine class c (os/arch/RAM tier[/isolation]) is in
// class target t: its leading whole segments (linux/arm is not linux/arm64), or, when t
// ends in "+" after a RAM tier such as linux/amd64/64g+, the same os/arch with that
// tier or a larger one (SYR-KX2YR).
func classMatches(c, t string) bool {
	if t == "" {
		return false
	}
	base, atLeast := strings.CutSuffix(t, "+")
	if !atLeast {
		t = strings.TrimSuffix(t, "/")
		return c == t || strings.HasPrefix(c, t+"/")
	}
	want, cs := strings.Split(base, "/"), strings.Split(c, "/")
	if len(cs) < len(want) {
		return false
	}
	last := len(want) - 1
	for i := range last {
		if cs[i] != want[i] {
			return false
		}
	}
	need, ok1 := RAMTierGB(want[last])
	have, ok2 := RAMTierGB(cs[last])
	return ok1 && ok2 && have >= need
}

// RAMTierGB parses a class's RAM tier segment ("64g").
func RAMTierGB(seg string) (int, bool) {
	n, ok := strings.CutSuffix(seg, "g")
	if !ok {
		return 0, false
	}
	v, err := strconv.Atoi(n)
	return v, err == nil && v > 0
}

// WorkFor is the scorer's view of work expected to peak at peakMB (0: no profile
// yet) placed for seed.
func WorkFor(peakMB uint64, seed string) placement.Work {
	return placement.Work{PeakMB: peakMB, Known: peakMB > 0, Seed: seed}
}

// SelectWorkerScored applies the hard filters (the selector: requirements, agent,
// permission mode; require rules; locality's eligibility; exhausted accounts; the
// placement gate), then ranks the rest with the placement scorer and picks one.
// activeCounts are the machines' occupied slots (slotUse). It also returns the ranking
// (best first), for explanations.
func SelectWorkerScored(
	workers []store.Worker,
	activeCounts map[string]int,
	selector fleetapi.WorkerSelector,
	agent string,
	permMode protocol.PermissionMode,
	opts PlacementOpts,
) (store.Worker, fleetapi.PlacementOutcome, bool) {
	if permMode == "" {
		permMode = protocol.PermissionFullAccess
	}
	var out fleetapi.PlacementOutcome
	var requires []store.PlacementRule
	for _, r := range opts.Rules {
		if r.Effect == store.RuleEffectRequire {
			requires = append(requires, r)
		}
	}
	out.Rules = opts.Rules
	byID := map[string]store.Worker{}
	var cands []placement.Candidate
	reject := func(w store.Worker, why string) {
		out.Rejected = append(out.Rejected, fleetapi.Rejection{WorkerID: w.ID, WorkerName: w.Name, Reason: why})
	}
	for _, w := range workers {
		if why := SelectorMismatch(w, selector, agent, permMode); why != "" {
			reject(w, why)
			continue
		}
		// Require rules narrow the machines the policy admitted (any of their targets).
		if len(requires) > 0 && !slices.ContainsFunc(requires, func(r store.PlacementRule) bool { return RuleTargets(r, w, opts.ClassOf) }) {
			reject(w, "a placement rule requires "+requires[0].Target)
			continue
		}
		c := placement.Candidate{ID: w.ID, Active: activeCounts[w.ID], Slots: max(activeCounts[w.ID]+1, 2), LastSeen: w.LastSeenAt}
		if opts.Locality != nil {
			matched, hasAll, ok := opts.Locality(w)
			if !ok {
				reject(w, "no checkout, and a bound repo has no remote to clone")
				continue
			}
			c.LocalityMatched, c.LocalityTotal = matched, matched
			if !hasAll {
				c.LocalityTotal = matched + 1 // at least one bound repo is missing here
			}
		}
		for _, r := range opts.Rules {
			if !RuleTargets(r, w, opts.ClassOf) {
				continue
			}
			switch r.Effect {
			case store.RuleEffectPrefer:
				c.RuleBonus += placement.RuleBonus
			case store.RuleEffectAvoid:
				c.RuleBonus -= placement.RuleBonus
			}
		}
		if f := protocol.DecodeMachineFacts(w.FactsJSON); f != nil {
			c.DiskFreeGB = f.DiskFreeGB
		}
		if opts.Headroom != nil {
			c.Headroom = opts.Headroom(w)
		}
		if opts.EpicAffinity != nil {
			c.EpicAffinity = opts.EpicAffinity(w)
		}
		if opts.Account != nil {
			acct, quota, known, why := opts.Account(w)
			if why != "" {
				reject(w, why)
				continue
			}
			c.Account, c.Quota, c.QuotaKnown = acct, quota, known
		}
		if opts.Gate != nil {
			reason, slots := opts.Gate(w)
			if reason != "" {
				reject(w, reason)
				continue
			}
			c.Slots = slots
		}
		byID[w.ID] = w
		cands = append(cands, c)
	}
	best, ranked, ok := placement.Choose(opts.Work, cands)
	out.Ranked = ranked
	if !ok {
		return store.Worker{}, out, false
	}
	return byID[best.ID], out, true
}
