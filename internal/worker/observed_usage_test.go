package worker

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestFreshObservedUsage(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	reset := now.Add(3 * time.Hour)
	in := []protocol.AgentRateLimit{
		{Window: "five_hour", UsedPercent: 10, ObservedAt: at(-2 * time.Hour)},                       // a first read's old record
		{Window: "five_hour", UsedPercent: 30, ObservedAt: at(-time.Minute)},                         // fresh
		{Window: "five_hour", UsedPercent: 20, ObservedAt: at(-5 * time.Minute)},                     // older than the one kept
		{Window: "seven_day", State: "exhausted", ResetsAt: &reset, ObservedAt: at(-48 * time.Hour)}, // old but still in force
		{Window: "", State: "exhausted", ObservedAt: at(-time.Minute)},                               // a hit naming no window
	}
	list, expedite := freshObservedUsage(in, now)
	if !expedite {
		t.Fatal("a fresh unnamed limit hit must ask for a poll")
	}
	if len(list) != 2 || list[0].Window != "five_hour" || list[0].UsedPercent != 30 || list[1].Window != "seven_day" {
		t.Fatalf("kept = %+v", list)
	}
	if _, expedite := freshObservedUsage([]protocol.AgentRateLimit{{State: "exhausted", ObservedAt: at(-time.Hour)}}, now); expedite {
		t.Fatal("an old unnamed limit hit asked for a poll")
	}
}

func TestJitterIntervalBounds(t *testing.T) {
	for range 1000 {
		if d := jitterInterval(10 * time.Minute); d < 8*time.Minute || d > 12*time.Minute {
			t.Fatalf("jitterInterval = %v", d)
		}
	}
}
