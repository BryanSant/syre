package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestInitialSlowStartCeiling(t *testing.T) {
	t.Parallel()
	// Daybreak: 24c / 32G -> base min(12, 8) = 8 -> slow-start seed = 4.
	daybreak := &protocol.MachineFacts{CPUCores: 24, RAMTotalMB: 32768}
	if got := initialSlowStartCeiling(daybreak, 0); got != 4 {
		t.Fatalf("daybreak seed = %d, want 4", got)
	}
	// Small 4c / 8G laptop -> base min(2, 2) = 2 -> seed = 2.
	laptop := &protocol.MachineFacts{CPUCores: 4, RAMTotalMB: 8192}
	if got := initialSlowStartCeiling(laptop, 0); got != 2 {
		t.Fatalf("laptop seed = %d, want 2", got)
	}
	// Tiny 2c / 4G box -> base 1 -> seed = 1.
	tiny := &protocol.MachineFacts{CPUCores: 2, RAMTotalMB: 4096}
	if got := initialSlowStartCeiling(tiny, 0); got != 1 {
		t.Fatalf("tiny seed = %d, want 1", got)
	}
	// Huge 64c / 128G server -> no hardcoded 12 cap; base 32 -> seed = 16.
	big := &protocol.MachineFacts{CPUCores: 64, RAMTotalMB: 131072}
	if got := initialSlowStartCeiling(big, 0); got != 16 {
		t.Fatalf("big seed = %d, want 16", got)
	}
	// Explicit user cap clamps downward.
	if got := initialSlowStartCeiling(daybreak, 3); got != 3 {
		t.Fatalf("explicit-clamped seed = %d, want 3", got)
	}
	// Without facts, safe default seed is 2.
	if got := initialSlowStartCeiling(nil, 0); got != 2 {
		t.Fatalf("no-facts seed = %d, want 2", got)
	}
}

func TestAIMDUnboundedDiscoveryAndBackoff(t *testing.T) {
	t.Parallel()
	var tr aimdTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	daybreak := &protocol.MachineFacts{CPUCores: 24, RAMTotalMB: 32768}
	healthyHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 16000}
	healthyLoad := &WorkerLoad{Score: 0.25}

	// Initial slow-start on daybreak starts at 4.
	eff, _ := tr.ceiling("w1", daybreak, 0)
	if eff != 4 {
		t.Fatalf("initial ceiling = %d, want 4", eff)
	}

	// Shed while 4 active -> drops immediately to 3.
	eff = tr.onShed("w1", 4, daybreak, 0, t0)
	if eff != 3 {
		t.Fatalf("after shed with 4 active: eff = %d, want 3", eff)
	}

	// Idle / below ceiling does not grow effective_max (demand-gated).
	tr.onHeartbeat("w1", 1, daybreak, 0, healthyHR, healthyLoad, false, t0.Add(1*time.Minute))
	eff = tr.onHeartbeat("w1", 1, daybreak, 0, healthyHR, healthyLoad, false, t0.Add(20*time.Minute))
	if eff != 3 {
		t.Fatalf("below-ceiling heartbeat grew eff to %d, want 3", eff)
	}

	// At ceiling (active == 3) and healthy for 15m -> increments to 4.
	tr.onHeartbeat("w1", 3, daybreak, 0, healthyHR, healthyLoad, false, t0.Add(21*time.Minute))
	eff = tr.onHeartbeat("w1", 3, daybreak, 0, healthyHR, healthyLoad, false, t0.Add(37*time.Minute))
	if eff != 4 {
		t.Fatalf("after clean window under demand: eff = %d, want 4", eff)
	}

	// Keeps discovering upward with no hardcoded ceiling (past 12!) as long as resources are healthy.
	cur := t0.Add(37 * time.Minute)
	for want := 5; want <= 15; want++ {
		tr.onHeartbeat("w1", want-1, daybreak, 0, healthyHR, healthyLoad, false, cur.Add(time.Minute))
		cur = cur.Add(17 * time.Minute)
		eff = tr.onHeartbeat("w1", want-1, daybreak, 0, healthyHR, healthyLoad, false, cur)
		if eff != want {
			t.Fatalf("unbounded discovery step: eff = %d, want %d", eff, want)
		}
	}

	// Low disk headroom pauses upward discovery.
	lowDisk := -2
	lowDiskHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 16000, DiskHeadroomGB: &lowDisk}
	tr.onHeartbeat("w1", 15, daybreak, 0, lowDiskHR, healthyLoad, false, cur.Add(time.Minute))
	eff = tr.onHeartbeat("w1", 15, daybreak, 0, lowDiskHR, healthyLoad, false, cur.Add(20*time.Minute))
	if eff != 15 {
		t.Fatalf("low disk should pause growth, got %d", eff)
	}

	// Explicit user cap (e.g. policy max_sessions or throttle) immediately clamps downward.
	eff, _ = tr.ceiling("w1", daybreak, 2)
	if eff != 2 {
		t.Fatalf("explicit cap clamp = %d, want 2", eff)
	}
}
