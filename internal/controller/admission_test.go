package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
)

func TestAdmissionPacingAndBypass(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Tight host (32G total, 12G headroom < 50%): second launch within 60s enters pacing.
	tightHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 12000}
	lightLoad := &WorkerLoad{Score: 0.25, Cause: LoadCauseCPU}

	tr.recordLaunch("w1", 0, t0)
	adm := tr.evaluate("w1", 1, 4, 4, tightHR, lightLoad, capacity.UnknownTaskPeakMB, t0.Add(20*time.Second))
	if adm.State != AdmissionPacing || adm.NextAdmitAt == nil {
		t.Fatalf("expected pacing during warmup, got %+v", adm)
	}

	// After pace window expires, machine accepts again.
	adm = tr.evaluate("w1", 1, 4, 4, tightHR, lightLoad, capacity.UnknownTaskPeakMB, t0.Add(65*time.Second))
	if adm.State != AdmissionAccepting {
		t.Fatalf("expected accepting after pace window, got %+v", adm)
	}

	// Plenty of RAM (>50% free) + light load bypasses pacing.
	plentyHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000}
	adm = tr.evaluate("w1", 1, 4, 4, plentyHR, lightLoad, capacity.UnknownTaskPeakMB, t0.Add(10*time.Second))
	if adm.State != AdmissionAccepting {
		t.Fatalf("expected pacing bypass with >50%% RAM free and light load, got %+v", adm)
	}
}

func TestAdmissionWatermarkHysteresisAndCooldown(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Hold band on load >= 0.70 even when RAM headroom still fits.
	hr := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 10000}
	adm := tr.evaluate("w1", 1, 4, 4, hr, &WorkerLoad{Score: 0.72, Cause: LoadCauseCPU}, capacity.UnknownTaskPeakMB, t0)
	if adm.State != AdmissionHolding {
		t.Fatalf("load 0.72 should hold, got %+v", adm)
	}

	// Hold band on RAM headroom < launch reserve.
	lowHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 2048}
	adm = tr.evaluate("w1", 0, 4, 4, lowHR, &WorkerLoad{Score: 0.30, Cause: LoadCauseMem}, capacity.UnknownTaskPeakMB, t0)
	if adm.State != AdmissionHolding {
		t.Fatalf("RAM headroom below 3072 MB reserve should hold, got %+v", adm)
	}

	// Shed cooldown takes precedence over everything.
	until := t0.Add(2 * time.Minute)
	coolHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000, ShedCooldownUntil: &until}
	adm = tr.evaluate("w1", 0, 4, 4, coolHR, &WorkerLoad{Score: 0.10, Cause: LoadCauseCPU}, capacity.UnknownTaskPeakMB, t0)
	if adm.State != AdmissionCoolingDown || adm.CooldownUntil == nil {
		t.Fatalf("shed cooldown should return cooling_down, got %+v", adm)
	}

	// Full ceiling.
	adm = tr.evaluate("w1", 4, 4, 4, hr, &WorkerLoad{Score: 0.20, Cause: LoadCauseCPU}, capacity.UnknownTaskPeakMB, t0)
	if adm.State != AdmissionFull {
		t.Fatalf("active == effectiveMax should return full, got %+v", adm)
	}
}

func TestAdmissionProvisionalReserveDecay(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tr.recordLaunch("w1", 0, t0)
	if got := tr.provisionalReserveMB("w1", t0.Add(5*time.Second)); got != capacity.UnknownTaskPeakMB {
		t.Fatalf("provisional reserve = %d, want %d", got, capacity.UnknownTaskPeakMB)
	}
	if got := tr.provisionalReserveMB("w1", t0.Add(provisionalTTL+time.Second)); got != 0 {
		t.Fatalf("expired provisional reserve = %d, want 0", got)
	}
}
