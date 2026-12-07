package store

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// RecoveryCategories is the canonical ordered list of the failure categories a
// RecoveryPolicy can configure (SYR-8D5WZ).
var RecoveryCategories = []protocol.ErrorKind{
	protocol.ErrKindVerify,
	protocol.ErrKindAgentError,
	protocol.ErrKindTimeout,
	protocol.ErrKindOOM,
	protocol.ErrKindDiskFull,
	protocol.ErrKindUsageLimit,
	protocol.ErrKindRateLimit,
	protocol.ErrKindAuth,
	protocol.ErrKindModel,
	protocol.ErrKindNotFound,
	protocol.ErrKindMissingTool,
	// A checkout prep (.syre/checkout.toml) that failed: the repo or the machine needs a
	// fix before a retry can pass.
	protocol.ErrKindPrepare,
	// A stalled attempt: the hub ended it after its stall ladder
	// (docs/design/stall-handling.md).
	protocol.ErrKindStalled,
}

// Recovery actions that may appear in a failure recovery ladder (SYR-8D5WZ).
const (
	RecoveryActionRetrySame           = "retry_same"
	RecoveryActionSwitchModelOrAgent  = "switch_model_or_agent"
	RecoveryActionMigrateMachine      = "migrate_machine"
	RecoveryActionEscalateToDecisions = "escalate_to_decisions"
	RecoveryActionGiveUp              = "give_up"
)

// RecoveryActions is the canonical list of supported recovery actions.
var RecoveryActions = []string{
	RecoveryActionRetrySame,
	RecoveryActionSwitchModelOrAgent,
	RecoveryActionMigrateMachine,
	RecoveryActionEscalateToDecisions,
	RecoveryActionGiveUp,
}

// MaxRecoveryStepAttempts caps MaxAttempts on any single recovery step.
const MaxRecoveryStepAttempts = 10

// RecoveryStep is one ordered step in a category's failure recovery ladder.
type RecoveryStep struct {
	Action      string `json:"action"`
	MaxAttempts int    `json:"max_attempts,omitzero"`
}

// RecoveryPolicy configures per-failure-category recovery ladders (SYR-8D5WZ).
// The fleet default lives in controller settings; projects may override any subset
// of categories on Project.RecoveryPolicy.
type RecoveryPolicy struct {
	Ladders map[protocol.ErrorKind][]RecoveryStep `json:"ladders,omitempty"`
}

// ValidRecoveryCategory reports whether cat is a supported failure category.
func ValidRecoveryCategory(cat protocol.ErrorKind) bool {
	return slices.Contains(RecoveryCategories, cat)
}

// normalCategory is cat as a policy is written by hand: trimmed and lower-cased.
func normalCategory(cat protocol.ErrorKind) protocol.ErrorKind {
	return protocol.ErrorKind(strings.ToLower(strings.TrimSpace(string(cat))))
}

// ValidRecoveryAction reports whether action is a supported recovery ladder action.
func ValidRecoveryAction(action string) bool {
	return slices.Contains(RecoveryActions, strings.ToLower(strings.TrimSpace(action)))
}

// DefaultRecoveryPolicy returns the deterministic built-in recovery ladders for
// every supported failure category.
func DefaultRecoveryPolicy() *RecoveryPolicy {
	return &RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			protocol.ErrKindOOM: {
				{Action: RecoveryActionMigrateMachine},
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindDiskFull: {
				{Action: RecoveryActionMigrateMachine},
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindTimeout: {
				{Action: RecoveryActionMigrateMachine},
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindUsageLimit: {
				{Action: RecoveryActionSwitchModelOrAgent},
				{Action: RecoveryActionRetrySame, MaxAttempts: 1},
			},
			protocol.ErrKindRateLimit: {
				{Action: RecoveryActionSwitchModelOrAgent},
				{Action: RecoveryActionRetrySame, MaxAttempts: 1},
			},
			protocol.ErrKindAuth: {
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindModel: {
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindNotFound: {
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindMissingTool: {
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindPrepare: {
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindVerify: {
				{Action: RecoveryActionRetrySame, MaxAttempts: 2},
				{Action: RecoveryActionEscalateToDecisions},
			},
			protocol.ErrKindAgentError: {
				{Action: RecoveryActionRetrySame, MaxAttempts: 2},
				{Action: RecoveryActionEscalateToDecisions},
			},
			// A stalled attempt is retried once (its packet says what stalled it), then
			// the user decides.
			protocol.ErrKindStalled: {
				{Action: RecoveryActionRetrySame, MaxAttempts: 1},
				{Action: RecoveryActionEscalateToDecisions},
			},
		},
	}
}

// IsEmpty reports whether p has no configured recovery ladders.
func (p *RecoveryPolicy) IsEmpty() bool {
	if p == nil || len(p.Ladders) == 0 {
		return true
	}
	for _, steps := range p.Ladders {
		if len(steps) > 0 {
			return false
		}
	}
	return true
}

// NormalizeRecoveryPolicy returns a trimmed, canonicalized copy of p.
// For retry_same steps, MaxAttempts defaults to 1 when <= 0.
// Returns nil when p is nil or has no ladders.
func NormalizeRecoveryPolicy(p *RecoveryPolicy) *RecoveryPolicy {
	if p == nil || len(p.Ladders) == 0 {
		return nil
	}
	ladders := make(map[protocol.ErrorKind][]RecoveryStep, len(p.Ladders))
	for rawCat, rawSteps := range p.Ladders {
		cat := normalCategory(rawCat)
		if len(rawSteps) == 0 {
			continue
		}
		steps := make([]RecoveryStep, 0, len(rawSteps))
		for _, rs := range rawSteps {
			action := strings.ToLower(strings.TrimSpace(rs.Action))
			step := RecoveryStep{Action: action}
			if action == RecoveryActionRetrySame {
				attempts := rs.MaxAttempts
				if attempts <= 0 {
					attempts = 1
				}
				step.MaxAttempts = min(attempts, MaxRecoveryStepAttempts)
			} else if rs.MaxAttempts > 1 && (action == RecoveryActionSwitchModelOrAgent || action == RecoveryActionMigrateMachine) {
				step.MaxAttempts = min(rs.MaxAttempts, MaxRecoveryStepAttempts)
			}
			steps = append(steps, step)
		}
		ladders[cat] = steps
	}
	if len(ladders) == 0 {
		return nil
	}
	return &RecoveryPolicy{Ladders: ladders}
}

// ValidateRecoveryPolicy checks that every category, action, and attempt cap in p
// is valid. A nil or empty policy is valid (means inherit/default).
func ValidateRecoveryPolicy(p *RecoveryPolicy) error {
	if p == nil || len(p.Ladders) == 0 {
		return nil
	}
	for rawCat, steps := range p.Ladders {
		cat := normalCategory(rawCat)
		if !ValidRecoveryCategory(cat) {
			names := make([]string, len(RecoveryCategories))
			for i, c := range RecoveryCategories {
				names[i] = string(c)
			}
			return fmt.Errorf("invalid recovery category %q: must be one of %s", rawCat, strings.Join(names, ", "))
		}
		if len(steps) == 0 {
			return fmt.Errorf("category %q: ladder must contain at least one step", cat)
		}
		for i, step := range steps {
			action := strings.ToLower(strings.TrimSpace(step.Action))
			if !ValidRecoveryAction(action) {
				return fmt.Errorf("category %q step %d: invalid action %q: must be one of %s", cat, i, step.Action, strings.Join(RecoveryActions, ", "))
			}
			if step.MaxAttempts < 0 || step.MaxAttempts > MaxRecoveryStepAttempts {
				return fmt.Errorf("category %q step %d: max_attempts must be between 0 and %d", cat, i, MaxRecoveryStepAttempts)
			}
		}
	}
	return nil
}
