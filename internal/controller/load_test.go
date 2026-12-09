package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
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
