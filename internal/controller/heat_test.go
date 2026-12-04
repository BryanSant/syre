package controller

import (
	"math"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestHeatLevelThresholds(t *testing.T) {
	t.Parallel()
	cases := map[float64]string{0: HeatLight, 0.39: HeatLight, 0.4: HeatMedium, 0.75: HeatMedium, 0.751: HeatHeavy, 1: HeatHeavy}
	for score, want := range cases {
		if got := HeatLevel(score); got != want {
			t.Errorf("HeatLevel(%v) = %s, want %s", score, got, want)
		}
	}
}

func TestHeatComponentsAndCause(t *testing.T) {
	t.Parallel()
	gpu := 90.0
	cases := []struct {
		name      string
		m         *protocol.WorkerMetrics
		hr        *capacity.Headroom
		cores     int
		active    int
		max       int
		wantCause string
		wantRaw   float64
	}{
		{"idle", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, 0, 4, HeatCauseCPU, 0.05},
		{"32G desktop 50% ram stays light", &protocol.WorkerMetrics{CPUPercent: 12, MemUsedMB: 16384, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 14336}, 24, 0, 4, HeatCauseCPU, 0.12},
		{"32G desktop 65% ram stays light", &protocol.WorkerMetrics{CPUPercent: 7, MemUsedMB: 21299, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 9421}, 24, 0, 4, HeatCauseCPU, 0.07},
		{"64G host 80% ram with 10G headroom stays light", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 52428, MemTotalMB: 65536}, &capacity.Headroom{RAMMB: 10240}, 32, 0, 4, HeatCauseCPU, 0.10},
		{"8G host 60% ram with 2.4G headroom feels pressure", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 4915, MemTotalMB: 8192}, &capacity.Headroom{RAMMB: 2457}, 4, 0, 2, HeatCauseMem, math.Pow(1-2457.0/3686.4, 1.2)},
		{"cpu", &protocol.WorkerMetrics{CPUPercent: 80, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, 1, 4, HeatCauseCPU, 0.8},
		{"load does not inflate cpu", &protocol.WorkerMetrics{CPUPercent: 40, LoadAvg: 12, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, 0, 4, HeatCauseCPU, 0.4},
		{"memory tight", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 29491, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 1229}, 24, 0, 4, HeatCauseMem, math.Pow(1-1229.0/8192.0, 1.2)},
		{"memory exhausted", &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: -737}, 24, 0, 4, HeatCauseMem, 1.0},
		{"memory and swap under pressure", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 27852, MemTotalMB: 32768, SwapUsedMB: 1000, SwapTotalMB: 2000}, &capacity.Headroom{RAMMB: 4096}, 8, 0, 4, HeatCauseMem, math.Pow(0.5, 1.2) + 0.25},
		{"gpu", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000, GPUPercent: &gpu}, nil, 8, 0, 4, HeatCauseGPU, 0.9},
		{"full", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, 2, 2, HeatCauseSlots, 1},
		{"no metrics, scheduler default limit", nil, nil, 0, 1, 0, HeatCauseSlots, 1},
	}
	for _, c := range cases {
		raw, cause := rawHeat(HeatComponentsWithHeadroom(c.m, c.hr, c.cores, c.active, c.max))
		if cause != c.wantCause || math.Abs(raw-c.wantRaw) > 1e-6 {
			t.Errorf("%s: raw %v cause %s, want %v %s", c.name, raw, cause, c.wantRaw, c.wantCause)
		}
	}
}

func TestSmoothHeatAsymmetricEWMA(t *testing.T) {
	t.Parallel()
	if got := SmoothHeat(0, false, 0.9, 0); got != 0.9 {
		t.Fatalf("first sample = %v, want it as is", got)
	}
	// Instant snap upward at or above HeatSnapAt (e.g. sudden RAM cliff).
	if got := SmoothHeat(0.2, true, 0.96, 5*time.Second); got != 0.96 {
		t.Fatalf("spike >= HeatSnapAt should snap immediately: got %v, want 0.96", got)
	}
	// Rising below HeatSnapAt uses fast attack HeatTauUp.
	gotUp := SmoothHeat(0, true, 0.8, HeatTauUp)
	wantUp := 0.8 * (1 - math.Exp(-1))
	if math.Abs(gotUp-wantUp) > 1e-9 {
		t.Fatalf("rising after HeatTauUp: got %v, want %v", gotUp, wantUp)
	}
	// Falling uses slow release HeatTauDown (35s): 10s after a spike it stays elevated.
	gotDown := SmoothHeat(1.0, true, 0.1, 10*time.Second)
	if gotDown < 0.7 {
		t.Fatalf("falling decayed too fast after 10s: %v", gotDown)
	}
	wantDown := 1.0 + (1-math.Exp(-10.0/HeatTauDown.Seconds()))*(0.1-1.0)
	if math.Abs(gotDown-wantDown) > 1e-9 {
		t.Fatalf("falling after 10s: got %v, want %v", gotDown, wantDown)
	}
	if got := SmoothHeat(0.5, true, 1, 0); got != 0.5 {
		t.Fatalf("zero dt changed the score to %v", got)
	}
}

func TestHubHeatFloorsAndCooldown(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	idle := &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 16384, MemTotalMB: 32768}
	idleHR := &capacity.Headroom{RAMMB: 14336}

	wh := h.updateHeatWithHeadroom("w1", idle, idleHR, 24, 0, 4, t0)
	if wh.Level != HeatLight || wh.Full {
		t.Fatalf("idle 32G desktop: %+v", wh)
	}

	// Sudden spike to 96% RAM: immediately heavy on the very first heartbeat.
	spike := &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}
	spikeHR := &capacity.Headroom{RAMMB: -737}
	wh = h.updateHeatWithHeadroom("w1", spike, spikeHR, 24, 0, 4, t0.Add(10*time.Second))
	if wh.Level != HeatHeavy || wh.Cause != HeatCauseMem || wh.Score < 0.95 {
		t.Fatalf("96%% RAM spike should immediately be heavy: %+v", wh)
	}

	// After shed kills processes, RAM looks free again, but active shed cooldown keeps it heavy.
	until := t0.Add(2 * time.Minute)
	coolHR := &capacity.Headroom{RAMMB: 14336, ShedCooldownUntil: &until}
	wh = h.updateHeatWithHeadroom("w1", idle, coolHR, 24, 0, 4, t0.Add(45*time.Second))
	if wh.Level != HeatHeavy || wh.Cause != HeatCauseMem {
		t.Fatalf("shed cooldown should hold floor at heavy: %+v", wh)
	}

	// Once cooldown expires, score decays smoothly down.
	wh = h.updateHeatWithHeadroom("w1", idle, idleHR, 24, 0, 4, t0.Add(4*time.Minute))
	if wh.Level != HeatLight {
		t.Fatalf("after cooldown and decay should be light: %+v", wh)
	}

	// Slots full floor still holds immediately.
	wh = h.updateHeatWithHeadroom("w1", idle, idleHR, 24, 4, 4, t0.Add(4*time.Minute+10*time.Second))
	if wh.Level != HeatHeavy || !wh.Full || wh.Cause != HeatCauseSlots {
		t.Fatalf("full machine: %+v", wh)
	}

	if got := h.workerHeat("w1"); got == nil || got.Score != wh.Score {
		t.Fatalf("workerHeat = %+v", got)
	}
	h.forgetHeat("w1")
	if h.workerHeat("w1") != nil {
		t.Fatal("forgotten heat still reported")
	}
}
