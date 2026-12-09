// Package tokenbudgettest asserts tokenbudget limits in tests, keeping the testing
// package out of the production binaries that import tokenbudget.
package tokenbudgettest

import (
	"testing"

	"github.com/BryanSant/syre/internal/tokenbudget"
)

// Assert fails the test if payload exceeds budget tokens, reporting the measured
// size and the budget.
func Assert(t testing.TB, name, payload string, budget int) int {
	t.Helper()
	got := tokenbudget.Estimate(payload)
	if got > budget {
		t.Fatalf("token budget %q exceeded: measured %d tokens (%d bytes), budget <= %d", name, got, len(payload), budget)
	}
	t.Logf("token budget %q: %d / %d tokens (%d bytes)", name, got, budget, len(payload))
	return got
}
