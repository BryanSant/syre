package store

import (
	"fmt"
	"slices"
	"strings"
)

// Routing policy stages (SYR-7PHCM).
const (
	RoutingStagePlan        = "plan"
	RoutingStageImplement   = "implement"
	RoutingStageVerify      = "verify"
	RoutingStageReview      = "review"
	RoutingStageOrchestrate = "orchestrate"
)

// RoutingStages is the canonical list of supported routing policy stages.
var RoutingStages = []string{
	RoutingStagePlan,
	RoutingStageImplement,
	RoutingStageVerify,
	RoutingStageReview,
	RoutingStageOrchestrate,
}

// Routing selection strategies (SYR-7PHCM).
const (
	RoutingStrategyPriorityOrder   = "priority_order"
	RoutingStrategyLoadBalanceEven = "load_balance_even"
	RoutingStrategyBestOnMachine   = "best_on_machine"
)

// Routing exhaustion behaviors (SYR-7PHCM).
const (
	RoutingOnExhaustionFallbackToNext = "fallback_to_next"
	RoutingOnExhaustionWaitForReset   = "wait_for_reset"
)

// RoutingPolicy configures per-stage model/subscription routing waterfalls and
// exhaustion behavior (SYR-7PHCM). The fleet default lives in controller settings;
// projects may override any subset of stages on Project.RoutingPolicy.
type RoutingPolicy struct {
	Stages map[string][]RoutingRule `json:"stages,omitempty"`
}

// RoutingRule is one ordered routing rule within a stage.
type RoutingRule struct {
	Name         string          `json:"name,omitempty"`
	Match        *RoutingMatcher `json:"match,omitempty"`
	Pool         []RoutingEntry  `json:"pool"`
	Strategy     string          `json:"strategy,omitempty"`      // "priority_order" (default) | "load_balance_even" | "best_on_machine"
	OnExhaustion string          `json:"on_exhaustion,omitempty"` // "fallback_to_next" (default) | "wait_for_reset"
}

// RoutingMatcher optionally restricts a rule to matching issues.
// Non-empty fields are ANDed together; elements within Kinds, Labels, and Priority
// are ORed (the issue must match at least one element in each non-empty slice).
type RoutingMatcher struct {
	Kinds    []IssueKind `json:"kinds,omitempty"`
	Labels   []string    `json:"labels,omitempty"`
	Priority []string    `json:"priority,omitempty"`
	EpicID   string      `json:"epic_id,omitempty"`
}

// RoutingEntry is one candidate agent/account/model/effort tuple in a rule's Pool.
type RoutingEntry struct {
	AccountID string `json:"account_id,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// ValidRoutingStage reports whether stage is a supported routing stage name.
func ValidRoutingStage(stage string) bool {
	return slices.Contains(RoutingStages, strings.ToLower(strings.TrimSpace(stage)))
}

// ValidRoutingStrategy reports whether strategy is empty (default) or a valid strategy.
func ValidRoutingStrategy(strategy string) bool {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "", RoutingStrategyPriorityOrder, RoutingStrategyLoadBalanceEven, RoutingStrategyBestOnMachine:
		return true
	default:
		return false
	}
}

// ValidRoutingOnExhaustion reports whether behavior is empty (default) or a valid on_exhaustion value.
func ValidRoutingOnExhaustion(behavior string) bool {
	switch strings.ToLower(strings.TrimSpace(behavior)) {
	case "", RoutingOnExhaustionFallbackToNext, RoutingOnExhaustionWaitForReset:
		return true
	default:
		return false
	}
}

// IsEmpty reports whether p has no configured routing rules across any stage.
func (p *RoutingPolicy) IsEmpty() bool {
	if p == nil || len(p.Stages) == 0 {
		return true
	}
	for _, rules := range p.Stages {
		if len(rules) > 0 {
			return false
		}
	}
	return true
}

// NormalizeRoutingPolicy returns a trimmed, canonicalized copy of p with default
// strategy ("priority_order") and on_exhaustion ("fallback_to_next") applied.
// Returns nil when p is nil or has no rules.
func NormalizeRoutingPolicy(p *RoutingPolicy) *RoutingPolicy {
	if p == nil || len(p.Stages) == 0 {
		return nil
	}
	stages := make(map[string][]RoutingRule, len(p.Stages))
	for rawStage, rawRules := range p.Stages {
		stage := strings.ToLower(strings.TrimSpace(rawStage))
		if len(rawRules) == 0 {
			continue
		}
		rules := make([]RoutingRule, 0, len(rawRules))
		for _, rr := range rawRules {
			rule := RoutingRule{
				Name:         strings.TrimSpace(rr.Name),
				Strategy:     strings.ToLower(strings.TrimSpace(rr.Strategy)),
				OnExhaustion: strings.ToLower(strings.TrimSpace(rr.OnExhaustion)),
				Pool:         make([]RoutingEntry, 0, len(rr.Pool)),
			}
			if rule.Strategy == "" {
				rule.Strategy = RoutingStrategyPriorityOrder
			}
			if rule.OnExhaustion == "" {
				rule.OnExhaustion = RoutingOnExhaustionFallbackToNext
			}
			if rr.Match != nil {
				m := &RoutingMatcher{
					EpicID: strings.TrimSpace(rr.Match.EpicID),
				}
				for _, k := range rr.Match.Kinds {
					m.Kinds = append(m.Kinds, IssueKind(strings.ToLower(strings.TrimSpace(string(k)))))
				}
				for _, l := range rr.Match.Labels {
					m.Labels = append(m.Labels, strings.TrimSpace(l))
				}
				for _, pr := range rr.Match.Priority {
					m.Priority = append(m.Priority, strings.ToUpper(strings.TrimSpace(pr)))
				}
				if len(m.Kinds) > 0 || len(m.Labels) > 0 || len(m.Priority) > 0 || m.EpicID != "" {
					rule.Match = m
				}
			}
			for _, re := range rr.Pool {
				rule.Pool = append(rule.Pool, RoutingEntry{
					AccountID: strings.TrimSpace(re.AccountID),
					Agent:     strings.ToLower(strings.TrimSpace(re.Agent)),
					Model:     strings.TrimSpace(re.Model),
					Effort:    strings.ToLower(strings.TrimSpace(re.Effort)),
				})
			}
			rules = append(rules, rule)
		}
		stages[stage] = rules
	}
	if len(stages) == 0 {
		return nil
	}
	return &RoutingPolicy{Stages: stages}
}

// ValidateRoutingPolicy checks that every stage, matcher, pool entry, strategy,
// and exhaustion policy in p is valid. A nil or empty policy is valid (means unset).
func ValidateRoutingPolicy(p *RoutingPolicy) error {
	if p == nil || len(p.Stages) == 0 {
		return nil
	}
	for rawStage, rules := range p.Stages {
		stage := strings.ToLower(strings.TrimSpace(rawStage))
		if !ValidRoutingStage(stage) {
			return fmt.Errorf("invalid routing stage %q: must be one of %s", rawStage, strings.Join(RoutingStages, ", "))
		}
		for i, rule := range rules {
			if !ValidRoutingStrategy(rule.Strategy) {
				return fmt.Errorf("stage %q rule %d: invalid strategy %q: must be priority_order, load_balance_even, or best_on_machine", stage, i, rule.Strategy)
			}
			if !ValidRoutingOnExhaustion(rule.OnExhaustion) {
				return fmt.Errorf("stage %q rule %d: invalid on_exhaustion %q: must be fallback_to_next or wait_for_reset", stage, i, rule.OnExhaustion)
			}
			if len(rule.Pool) == 0 {
				return fmt.Errorf("stage %q rule %d: pool must contain at least one entry", stage, i)
			}
			for j, entry := range rule.Pool {
				if strings.TrimSpace(entry.Agent) == "" && strings.TrimSpace(entry.AccountID) == "" {
					return fmt.Errorf("stage %q rule %d pool[%d]: agent or account_id is required", stage, i, j)
				}
			}
			if rule.Match != nil {
				for _, k := range rule.Match.Kinds {
					norm := IssueKind(strings.ToLower(strings.TrimSpace(string(k))))
					if !ValidIssueKind(norm) {
						return fmt.Errorf("stage %q rule %d: invalid match.kinds value %q", stage, i, k)
					}
				}
				for _, pr := range rule.Match.Priority {
					norm := strings.ToUpper(strings.TrimSpace(pr))
					if !ValidIssuePriority(norm) {
						return fmt.Errorf("stage %q rule %d: invalid match.priority value %q", stage, i, pr)
					}
				}
				for _, l := range rule.Match.Labels {
					if strings.TrimSpace(l) == "" {
						return fmt.Errorf("stage %q rule %d: match.labels cannot contain empty strings", stage, i)
					}
				}
			}
		}
	}
	return nil
}
