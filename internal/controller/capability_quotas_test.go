package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestQuotasFromAccounts(t *testing.T) {
	t.Parallel()
	reset := time.Date(2026, 11, 23, 18, 0, 0, 0, time.UTC)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	accounts := []protocol.AgentAccount{
		{ID: "claude", Label: "Claude", Usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 42, ResetsAt: &reset}}},
		{ID: "claude2", Label: "Claude 2", Usage: []protocol.AgentRateLimit{{Window: "seven_day", UsedPercent: 97, State: "exhausted", ResetsAt: &reset}}},
		{ID: "copilot", Label: "Copilot", Usage: []protocol.AgentRateLimit{{Window: "monthly_premium", UsedPercent: 130}}},
		{ID: "grok", Label: "Grok"},
		{ID: "mock", Agent: "mock", Label: "Mock", Usage: []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 12}}},
	}
	qs := quotasFromAccounts(accounts, "w1", now)
	if len(qs) != 3 {
		t.Fatalf("quotas = %+v", qs)
	}
	want := []struct {
		provider, window string
		pct              float64
	}{{"claude", "5h", 42}, {"claude2", "7d", 100}, {"copilot", "premium", 100}}
	for i, w := range want {
		q := qs[i]
		if q.Provider != w.provider || q.WindowLabel != w.window || q.UsedPercent != w.pct || q.WorkerID != "w1" || !q.UpdatedAt.Equal(now) {
			t.Errorf("quota %d = %+v, want %+v", i, q, w)
		}
	}
	if qs[0].ResetAt == nil || !qs[0].ResetAt.Equal(reset) || qs[1].Label != "Claude 2" {
		t.Errorf("unexpected quota details: %+v", qs)
	}
}

// A bucket's label names its quota (SYR-W1GXW).
func TestQuotaWindowLabelPrefersBucketLabel(t *testing.T) {
	t.Parallel()
	accounts := []protocol.AgentAccount{{ID: "cursor", Agent: "cursor", Usage: []protocol.AgentRateLimit{
		{Window: "monthly_cursor_models", Label: "Cursor Models", UsedPercent: 30},
		{Window: "five_hour", UsedPercent: 10},
	}}}
	q := quotasFromAccounts(accounts, "w1", time.Now())
	if len(q) != 2 || q[0].WindowLabel != "Cursor Models" || q[1].WindowLabel != "5h" {
		t.Fatalf("%+v", q)
	}
}
