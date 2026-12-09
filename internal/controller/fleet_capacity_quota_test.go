package controller

import (
	"slices"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
)

// A provider's maximum remaining share does not depend on the order its accounts come
// in (it used to, when one account's usage was unknown).
func TestProviderQuotasIgnoreAccountOrder(t *testing.T) {
	known := protocol.AgentAccount{ID: "a", Agent: "claude", Usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 70}}}
	unknown := protocol.AgentAccount{ID: "b", Agent: "claude"}
	now := time.Now()
	first := providerQuotas([]protocol.AgentAccount{known, unknown}, now)
	second := providerQuotas([]protocol.AgentAccount{unknown, known}, now)
	if !slices.EqualFunc(first, second, func(a, b fleetapi.ProviderQuotaSummary) bool { return a == b }) {
		t.Fatalf("order changed the summary: %+v vs %+v", first, second)
	}
	if len(first) != 1 || first[0].MaxRemainingPct != 100 || first[0].MinRemainingPct != 30 || first[0].AccountsAvailable != 2 {
		t.Fatalf("summary = %+v, want min 30, max 100, 2 available", first)
	}
}
