package store

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestRecoveryPolicyDefaultsCoverAllCategories(t *testing.T) {
	t.Parallel()
	def := DefaultRecoveryPolicy()
	if err := ValidateRecoveryPolicy(def); err != nil {
		t.Fatalf("DefaultRecoveryPolicy invalid: %v", err)
	}
	for _, cat := range RecoveryCategories {
		steps := def.Ladders[cat]
		if len(steps) == 0 {
			t.Errorf("DefaultRecoveryPolicy missing ladder for %q", cat)
		}
	}
}

func TestRecoveryPolicyNormalizeAndValidate(t *testing.T) {
	t.Parallel()
	if err := ValidateRecoveryPolicy(nil); err != nil {
		t.Fatalf("nil policy should be valid: %v", err)
	}
	if err := ValidateRecoveryPolicy(&RecoveryPolicy{}); err != nil {
		t.Fatalf("empty policy should be valid: %v", err)
	}

	// Normalization trims/lowercases and defaults retry_same max_attempts to 1.
	norm := NormalizeRecoveryPolicy(&RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			" OOM ": {
				{Action: " MIGRATE_MACHINE "},
				{Action: " RETRY_SAME ", MaxAttempts: 0},
			},
		},
	})
	if norm == nil || len(norm.Ladders[protocol.ErrKindOOM]) != 2 {
		t.Fatalf("unexpected normalized policy: %+v", norm)
	}
	if norm.Ladders[protocol.ErrKindOOM][0].Action != RecoveryActionMigrateMachine {
		t.Errorf("step 0 = %+v, want migrate_machine", norm.Ladders[protocol.ErrKindOOM][0])
	}
	if norm.Ladders[protocol.ErrKindOOM][1].Action != RecoveryActionRetrySame || norm.Ladders[protocol.ErrKindOOM][1].MaxAttempts != 1 {
		t.Errorf("step 1 = %+v, want retry_same(1)", norm.Ladders[protocol.ErrKindOOM][1])
	}

	// Invalid category.
	if err := ValidateRecoveryPolicy(&RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			"bogus": {{Action: RecoveryActionGiveUp}},
		},
	}); err == nil {
		t.Fatal("expected error for invalid category")
	}

	// Empty ladder.
	if err := ValidateRecoveryPolicy(&RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			protocol.ErrKindOOM: {},
		},
	}); err == nil {
		t.Fatal("expected error for empty ladder")
	}

	// Invalid action.
	if err := ValidateRecoveryPolicy(&RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			protocol.ErrKindOOM: {{Action: "teleport"}},
		},
	}); err == nil {
		t.Fatal("expected error for invalid action")
	}

	// Out-of-range max_attempts.
	if err := ValidateRecoveryPolicy(&RecoveryPolicy{
		Ladders: map[protocol.ErrorKind][]RecoveryStep{
			protocol.ErrKindVerify: {{Action: RecoveryActionRetrySame, MaxAttempts: 99}},
		},
	}); err == nil {
		t.Fatal("expected error for max_attempts > 10")
	}
}
