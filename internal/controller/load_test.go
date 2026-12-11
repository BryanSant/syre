package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestHubLoadFloorsAndCooldown(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	idle := &protocol.WorkerMetrics{CPUPercent: 10, MemUsedMB: 16384, MemTotalMB: 32768}
	idleHR := &capacity.Headroom{RAMMB: 14336}

	wh := h.updateLoadWithHeadroom("w1", idle, idleHR, false, t0)
	if wh.Level != capacity.LoadLight || wh.Full {
		t.Fatalf("idle 32G desktop: %+v", wh)
	}

	// Sudden spike to 96% RAM: immediately heavy on the very first heartbeat.
	spike := &protocol.WorkerMetrics{CPUPercent: 27, MemUsedMB: 31457, MemTotalMB: 32768}
	spikeHR := &capacity.Headroom{RAMMB: -737}
	wh = h.updateLoadWithHeadroom("w1", spike, spikeHR, false, t0.Add(10*time.Second))
	if wh.Level != capacity.LoadHeavy || wh.Cause != capacity.LoadCauseMem || wh.Score < 0.95 {
		t.Fatalf("96%% RAM spike should immediately be heavy: %+v", wh)
	}

	// After shed kills processes, RAM looks free again, but active shed cooldown keeps it heavy.
	until := t0.Add(2 * time.Minute)
	coolHR := &capacity.Headroom{RAMMB: 14336, ShedCooldownUntil: &until}
	wh = h.updateLoadWithHeadroom("w1", idle, coolHR, false, t0.Add(45*time.Second))
	if wh.Level != capacity.LoadHeavy || wh.Cause != capacity.LoadCauseMem {
		t.Fatalf("shed cooldown should hold floor at heavy: %+v", wh)
	}

	// Once cooldown expires, score decays smoothly down.
	wh = h.updateLoadWithHeadroom("w1", idle, idleHR, false, t0.Add(4*time.Minute))
	if wh.Level != capacity.LoadLight {
		t.Fatalf("after cooldown and decay should be light: %+v", wh)
	}

	// Reaching the session limit the user set sets Full without inflating resource demand/load.
	wh = h.updateLoadWithHeadroom("w1", idle, idleHR, true, t0.Add(4*time.Minute+10*time.Second))
	if !wh.Full || wh.Level != capacity.LoadLight || wh.HoldScore() >= HoldLoadThreshold {
		t.Fatalf("full machine with light resources should stay light: %+v", wh)
	}

	if got := h.workerLoad("w1"); got == nil || got.Score != wh.Score {
		t.Fatalf("workerLoad = %+v", got)
	}
	h.forgetLoad("w1")
	if h.workerLoad("w1") != nil {
		t.Fatal("forgotten load still reported")
	}
}

func TestHubSessionLoadSmoothingAndPruning(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := store.Worker{ID: "w1", FactsJSON: `{"cpu_cores":16,"ram_total_mb":32768}`}

	// First sample: busy build task + idle chat + observed session.
	raw := &protocol.WorkerMetrics{
		CPUPercent: 80,
		MemTotalMB: 32768,
		Load: &protocol.MachineLoad{
			At: t0,
			Sessions: []protocol.SessionLoad{
				{TaskID: "t1", CPUPercent: 1440, RSSMB: 2048, Procs: 12},
				{ChatID: "c1", CPUPercent: 0.4, RSSMB: 256, Procs: 1},
				{ExternalID: "ext1", CPUPercent: 10, RSSMB: 16384, Procs: 2},
			},
		},
	}
	got := h.withSmoothedSessionLoads("w1", w, raw, t0)
	// Caller's slice must not be mutated.
	if raw.Load.Sessions[0].Score != 0 {
		t.Fatalf("input slice mutated: %+v", raw.Load.Sessions[0])
	}
	if len(got.Load.Sessions) != 3 {
		t.Fatalf("len(sessions) = %d, want 3", len(got.Load.Sessions))
	}
	if s := got.Load.Sessions[0]; s.Score != 0.9 || s.Cause != protocol.SessionLoadCauseCPU {
		t.Fatalf("busy task = %+v, want score 0.9 cpu", s)
	}
	if s := got.Load.Sessions[1]; s.Score >= 0.02 || s.Cause != protocol.SessionLoadCauseMem {
		t.Fatalf("idle chat = %+v, want tiny mem score", s)
	}
	if s := got.Load.Sessions[2]; s.Score != 0.5 || s.Cause != protocol.SessionLoadCauseMem {
		t.Fatalf("observed mem hog = %+v, want score 0.5 mem", s)
	}

	// Duplicate heartbeat with identical Load.At must not advance EWMA decay.
	dup := &protocol.WorkerMetrics{
		MemTotalMB: 32768,
		Load: &protocol.MachineLoad{
			At:       t0,
			Sessions: []protocol.SessionLoad{{TaskID: "t1", CPUPercent: 0, RSSMB: 256, Procs: 1}},
		},
	}
	gotDup := h.withSmoothedSessionLoads("w1", w, dup, t0.Add(5*time.Second))
	if gotDup.Load.Sessions[0].Score != 0.9 {
		t.Fatalf("duplicate sample timestamp decayed score to %v, want 0.9", gotDup.Load.Sessions[0].Score)
	}

	// 12 seconds later (one SessionLoadTauDown): idle t1 cools cleanly below medium; c1/ext1 were pruned.
	cool := &protocol.WorkerMetrics{
		MemTotalMB: 32768,
		Load: &protocol.MachineLoad{
			At:       t0.Add(12 * time.Second),
			Sessions: []protocol.SessionLoad{{TaskID: "t1", CPUPercent: 0, RSSMB: 256, Procs: 1}},
		},
	}
	gotCool := h.withSmoothedSessionLoads("w1", w, cool, t0.Add(12*time.Second))
	if sc := gotCool.Load.Sessions[0].Score; sc >= capacity.LoadMediumAt || sc <= 0.25 {
		t.Fatalf("after 12s decay score = %v, want between 0.25 and %v", sc, capacity.LoadMediumAt)
	}
	h.load.mu.Lock()
	nTracked := len(h.load.sessions["w1"])
	h.load.mu.Unlock()
	if nTracked != 1 {
		t.Fatalf("pruned session map has %d entries, want 1", nTracked)
	}

	// forgetLoad clears per-session EWMA state for the worker.
	h.forgetLoad("w1")
	h.load.mu.Lock()
	_, still := h.load.sessions["w1"]
	h.load.mu.Unlock()
	if still {
		t.Fatal("forgetLoad did not clear per-session EWMA state")
	}
}
