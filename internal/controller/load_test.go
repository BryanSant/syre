package controller

import (
	"math"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestLoadLevelThresholds(t *testing.T) {
	t.Parallel()
	cases := map[float64]string{0: LoadLight, 0.39: LoadLight, 0.4: LoadMedium, 0.75: LoadMedium, 0.751: LoadHeavy, 1: LoadHeavy}
	for score, want := range cases {
		if got := LoadLevel(score); got != want {
			t.Errorf("LoadLevel(%v) = %s, want %s", score, got, want)
		}
	}
}

func TestLoadComponentsAndCause(t *testing.T) {
	t.Parallel()
	gpu := 90.0
	lowDisk := -1
	cases := []struct {
		name      string
		m         *protocol.WorkerMetrics
		hr        *capacity.Headroom
		cores     int
		wantCause string
		wantRaw   float64
	}{
		{"idle", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, LoadCauseCPU, 0.05},
		{"32G desktop 50% ram stays light", &protocol.WorkerMetrics{CPUPercent: 12, MemUsedMB: 16384, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 14336}, 24, LoadCauseCPU, 0.12},
		{"32G desktop 65% ram stays light", &protocol.WorkerMetrics{CPUPercent: 7, MemUsedMB: 21299, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 9421}, 24, LoadCauseCPU, 0.07},
		{"64G host 80% ram with 10G headroom stays light", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 52428, MemTotalMB: 65536}, &capacity.Headroom{RAMMB: 10240}, 32, LoadCauseCPU, 0.10},
		{"8G host 60% ram with 2.4G headroom feels pressure", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 4915, MemTotalMB: 8192}, &capacity.Headroom{RAMMB: 2457}, 4, LoadCauseMem, math.Pow(1-2457.0/3686.4, 1.2)},
		{"cpu", &protocol.WorkerMetrics{CPUPercent: 80, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, LoadCauseCPU, 0.8},
		{"load does not inflate cpu", &protocol.WorkerMetrics{CPUPercent: 40, LoadAvg: 12, MemUsedMB: 3000, MemTotalMB: 10000}, nil, 8, LoadCauseCPU, 0.4},
		{"memory tight", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 29491, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: 1229}, 24, LoadCauseMem, math.Pow(1-1229.0/8192.0, 1.2)},
		{"memory exhausted", &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}, &capacity.Headroom{RAMMB: -737}, 24, LoadCauseMem, 1.0},
		{"memory and swap under pressure", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 27852, MemTotalMB: 32768, SwapUsedMB: 1000, SwapTotalMB: 2000}, &capacity.Headroom{RAMMB: 4096}, 8, LoadCauseMem, math.Pow(0.5, 1.2) + 0.25},
		{"gpu", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000, GPUPercent: &gpu}, nil, 8, LoadCauseGPU, 0.9},
		{"disk exhausted", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000}, &capacity.Headroom{RAMMB: 7000, DiskHeadroomGB: &lowDisk}, 8, LoadCauseDisk, 1.0},
		{"no metrics", nil, nil, 0, LoadCauseCPU, 0},
	}
	for _, c := range cases {
		raw, cause := rawLoad(LoadComponentsWithHeadroom(c.m, c.hr, c.cores))
		if cause != c.wantCause || math.Abs(raw-c.wantRaw) > 1e-6 {
			t.Errorf("%s: raw %v cause %s, want %v %s", c.name, raw, cause, c.wantRaw, c.wantCause)
		}
	}
}

func TestSmoothLoadAsymmetricEWMA(t *testing.T) {
	t.Parallel()
	if got := SmoothLoad(0, false, 0.9, 0); got != 0.9 {
		t.Fatalf("first sample = %v, want it as is", got)
	}
	// Instant snap upward at or above LoadSnapAt (e.g. sudden RAM cliff).
	if got := SmoothLoad(0.2, true, 0.96, 5*time.Second); got != 0.96 {
		t.Fatalf("spike >= LoadSnapAt should snap immediately: got %v, want 0.96", got)
	}
	// Rising below LoadSnapAt uses fast attack LoadTauUp.
	gotUp := SmoothLoad(0, true, 0.8, LoadTauUp)
	wantUp := 0.8 * (1 - math.Exp(-1))
	if math.Abs(gotUp-wantUp) > 1e-9 {
		t.Fatalf("rising after LoadTauUp: got %v, want %v", gotUp, wantUp)
	}
	// Falling uses slow release LoadTauDown (35s): 10s after a spike it stays elevated.
	gotDown := SmoothLoad(1.0, true, 0.1, 10*time.Second)
	if gotDown < 0.7 {
		t.Fatalf("falling decayed too fast after 10s: %v", gotDown)
	}
	wantDown := 1.0 + (1-math.Exp(-10.0/LoadTauDown.Seconds()))*(0.1-1.0)
	if math.Abs(gotDown-wantDown) > 1e-9 {
		t.Fatalf("falling after 10s: got %v, want %v", gotDown, wantDown)
	}
	if got := SmoothLoad(0.5, true, 1, 0); got != 0.5 {
		t.Fatalf("zero dt changed the score to %v", got)
	}
}

func TestHubLoadFloorsAndCooldown(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	idle := &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 16384, MemTotalMB: 32768}
	idleHR := &capacity.Headroom{RAMMB: 14336}

	wh := h.updateLoadWithHeadroom("w1", idle, idleHR, 24, false, t0)
	if wh.Level != LoadLight || wh.Full {
		t.Fatalf("idle 32G desktop: %+v", wh)
	}

	// Sudden spike to 96% RAM: immediately heavy on the very first heartbeat.
	spike := &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}
	spikeHR := &capacity.Headroom{RAMMB: -737}
	wh = h.updateLoadWithHeadroom("w1", spike, spikeHR, 24, false, t0.Add(10*time.Second))
	if wh.Level != LoadHeavy || wh.Cause != LoadCauseMem || wh.Score < 0.95 {
		t.Fatalf("96%% RAM spike should immediately be heavy: %+v", wh)
	}

	// After shed kills processes, RAM looks free again, but active shed cooldown keeps it heavy.
	until := t0.Add(2 * time.Minute)
	coolHR := &capacity.Headroom{RAMMB: 14336, ShedCooldownUntil: &until}
	wh = h.updateLoadWithHeadroom("w1", idle, coolHR, 24, false, t0.Add(45*time.Second))
	if wh.Level != LoadHeavy || wh.Cause != LoadCauseMem {
		t.Fatalf("shed cooldown should hold floor at heavy: %+v", wh)
	}

	// Once cooldown expires, score decays smoothly down.
	wh = h.updateLoadWithHeadroom("w1", idle, idleHR, 24, false, t0.Add(4*time.Minute))
	if wh.Level != LoadLight {
		t.Fatalf("after cooldown and decay should be light: %+v", wh)
	}

	// Reaching the AIMD concurrency ceiling sets Full without inflating resource demand/load.
	wh = h.updateLoadWithHeadroom("w1", idle, idleHR, 24, true, t0.Add(4*time.Minute+10*time.Second))
	if !wh.Full || wh.Level != LoadLight || wh.holdScore() >= HoldLoadThreshold {
		t.Fatalf("full machine with light resources should stay light for AIMD recovery: %+v", wh)
	}

	if got := h.workerLoad("w1"); got == nil || got.Score != wh.Score {
		t.Fatalf("workerLoad = %+v", got)
	}
	h.forgetLoad("w1")
	if h.workerLoad("w1") != nil {
		t.Fatal("forgotten load still reported")
	}
}
