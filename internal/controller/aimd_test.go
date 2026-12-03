package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestDeriveHardwareHardCap(t *testing.T) {
	t.Parallel()
	// Daybreak: 24c / 32G -> min(12, 8) = 8.
	daybreak := &protocol.MachineFacts{CPUCores: 24, RAMTotalMB: 32768}
	if got := deriveHardwareHardCap(daybreak, nil, 2); got != 8 {
		t.Fatalf("daybreak hardCap = %d, want 8", got)
	}
	// Small 4c / 8G laptop -> min(2, 2) = 2.
	laptop := &protocol.MachineFacts{CPUCores: 4, RAMTotalMB: 8192}
	if got := deriveHardwareHardCap(laptop, nil, 2); got != 2 {
		t.Fatalf("laptop hardCap = %d, want 2", got)
	}
	// Huge 64c / 128G server -> capped at MaxDerivedHardCap (12).
	big := &protocol.MachineFacts{CPUCores: 64, RAMTotalMB: 131072}
	if got := deriveHardwareHardCap(big, nil, 2); got != MaxDerivedHardCap {
		t.Fatalf("big hardCap = %d, want %d", got, MaxDerivedHardCap)
	}
	// Policy max_sessions clamps downward.
	pol := &protocol.MachinePolicy{MaxSessions: 3}
	if got := deriveHardwareHardCap(daybreak, pol, 2); got != 3 {
		t.Fatalf("policy-clamped hardCap = %d, want 3", got)
	}
	// Without facts, falls back to configured MaxConcurrent.
	if got := deriveHardwareHardCap(nil, nil, 4); got != 4 {
		t.Fatalf("no-facts fallback = %d, want 4", got)
	}
}

func TestAIMDBackoffAndRecovery(t *testing.T) {
	t.Parallel()
	var tr aimdTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Initial slow-start on hardCap=8 starts at 4.
	eff, hard, _ := tr.limits("w1", 8)
	if eff != 4 || hard != 8 {
		t.Fatalf("initial limits = (%d, %d), want (4, 8)", eff, hard)
	}

	// Shed while 4 active -> drops immediately to 3.
	eff = tr.onShed("w1", 4, 8, t0)
	if eff != 3 {
		t.Fatalf("after shed with 4 active: eff = %d, want 3", eff)
	}

	// Idle / below ceiling does not grow effective_max (demand-gated).
	healthy := &WorkerHeat{Score: 0.25}
	tr.onHeartbeat("w1", 1, 8, healthy, false, t0.Add(1*time.Minute))
	eff = tr.onHeartbeat("w1", 1, 8, healthy, false, t0.Add(20*time.Minute))
	if eff != 3 {
		t.Fatalf("below-ceiling heartbeat grew eff to %d, want 3", eff)
	}

	// At ceiling (active == 3) and healthy for 15m -> increments to 4.
	tr.onHeartbeat("w1", 3, 8, healthy, false, t0.Add(21*time.Minute))
	eff = tr.onHeartbeat("w1", 3, 8, healthy, false, t0.Add(37*time.Minute))
	if eff != 4 {
		t.Fatalf("after clean window under demand: eff = %d, want 4", eff)
	}

	// Directive clamping hardCap down to 2 immediately clamps effective_max to 2.
	eff, hard, _ = tr.limits("w1", 2)
	if eff != 2 || hard != 2 {
		t.Fatalf("directive clamp = (%d, %d), want (2, 2)", eff, hard)
	}
}
