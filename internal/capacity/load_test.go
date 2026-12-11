package capacity

import (
	"math"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestLoadLevelThresholds(t *testing.T) {
	t.Parallel()
	cases := map[float64]LoadLevel{0: LoadLight, 0.39: LoadLight, 0.4: LoadMedium, 0.75: LoadMedium, 0.751: LoadHeavy, 1: LoadHeavy}
	for score, want := range cases {
		if got := LoadLevelOf(score); got != want {
			t.Errorf("LoadLevelOf(%v) = %s, want %s", score, got, want)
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
		hr        *Headroom
		wantCause LoadCause
		wantRaw   float64
	}{
		{"idle", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 3000, MemTotalMB: 10000}, nil, LoadCauseCPU, 0.05},
		{"32G desktop 50% ram stays light", &protocol.WorkerMetrics{CPUPercent: 12, MemUsedMB: 16384, MemTotalMB: 32768}, &Headroom{RAMMB: 14336}, LoadCauseCPU, 0.12},
		{"32G desktop 65% ram stays light", &protocol.WorkerMetrics{CPUPercent: 7, MemUsedMB: 21299, MemTotalMB: 32768}, &Headroom{RAMMB: 9421}, LoadCauseCPU, 0.07},
		{"64G host 80% ram with 10G headroom stays light", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 52428, MemTotalMB: 65536}, &Headroom{RAMMB: 10240}, LoadCauseCPU, 0.10},
		{"8G host 60% ram with 2.4G headroom feels pressure", &protocol.WorkerMetrics{CPUPercent: 5, MemUsedMB: 4915, MemTotalMB: 8192}, &Headroom{RAMMB: 2457}, LoadCauseMem, math.Pow(1-2457.0/3686.4, 1.2)},
		{"cpu", &protocol.WorkerMetrics{CPUPercent: 80, MemUsedMB: 3000, MemTotalMB: 10000}, nil, LoadCauseCPU, 0.8},
		{"load does not inflate cpu", &protocol.WorkerMetrics{CPUPercent: 40, LoadAvg: 12, MemUsedMB: 3000, MemTotalMB: 10000}, nil, LoadCauseCPU, 0.4},
		{"memory tight", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 29491, MemTotalMB: 32768}, &Headroom{RAMMB: 1229}, LoadCauseMem, math.Pow(1-1229.0/8192.0, 1.2)},
		{"memory exhausted", &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}, &Headroom{RAMMB: -737}, LoadCauseMem, 1.0},
		{"memory and swap under pressure", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 27852, MemTotalMB: 32768, SwapUsedMB: 1000, SwapTotalMB: 2000}, &Headroom{RAMMB: 4096}, LoadCauseMem, math.Pow(0.5, 1.2) + 0.25},
		{"gpu", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000, GPUPercent: &gpu}, nil, LoadCauseGPU, 0.9},
		{"disk exhausted", &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 3000, MemTotalMB: 10000}, &Headroom{RAMMB: 7000, DiskHeadroomGB: &lowDisk}, LoadCauseDisk, 1.0},
		{"no metrics", nil, nil, LoadCauseCPU, 0},
	}
	for _, c := range cases {
		raw, cause := RawLoad(LoadComponents(c.m, c.hr))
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

func TestSessionRawLoadAndSmoothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		cpuPct    float64
		rssMB     uint64
		cores     int
		memTotal  uint64
		wantRaw   float64
		wantCause protocol.SessionLoadCause
	}{
		{"idle session", 0.5, 256, 16, 32768, 256.0 / 32768.0, protocol.SessionLoadCauseMem},
		{"cpu heavy", 1200, 1024, 16, 32768, 0.75, protocol.SessionLoadCauseCPU},
		{"mem heavy", 50, 12288, 16, 16384, 0.75, protocol.SessionLoadCauseMem},
		{"tie breaks to cpu", 800, 8192, 16, 16384, 0.5, protocol.SessionLoadCauseCPU},
		{"clamped above 1", 2000, 40000, 8, 16384, 1.0, protocol.SessionLoadCauseCPU},
		{"unknown capacity", 400, 2048, 0, 0, 0, protocol.SessionLoadCauseCPU},
	}
	for _, c := range cases {
		raw, cause := SessionRawLoad(c.cpuPct, c.rssMB, c.cores, c.memTotal)
		if cause != c.wantCause || math.Abs(raw-c.wantRaw) > 1e-6 {
			t.Errorf("%s: raw=%v cause=%s, want %v %s", c.name, raw, cause, c.wantRaw, c.wantCause)
		}
	}

	// Instant snap upward at >= LoadSnapAt.
	if got := SmoothSessionLoad(0.1, true, 0.9, 5*time.Second); got != 0.9 {
		t.Fatalf("snap upward = %v, want 0.9", got)
	}
	// Release uses SessionLoadTauDown (12s), cooling much faster than host LoadTauDown (35s).
	gotDown := SmoothSessionLoad(0.9, true, 0, 10*time.Second)
	wantDown := 0.9 * math.Exp(-10.0/SessionLoadTauDown.Seconds())
	if math.Abs(gotDown-wantDown) > 1e-9 {
		t.Fatalf("session decay after 10s = %v, want %v", gotDown, wantDown)
	}
	if gotDown >= LoadMediumAt {
		t.Fatalf("session should cool below medium within 10s (got %v)", gotDown)
	}
}
