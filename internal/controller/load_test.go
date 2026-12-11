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

func TestHubSessionLoadSmoothingAndPruning(t *testing.T) {
	t.Parallel()
	h := &Hub{}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	size := machineSize{cpuCores: 16, ramTotalMB: 32768}
	sample := func(at time.Time, sessions ...protocol.SessionLoad) *protocol.WorkerMetrics {
		m := &protocol.WorkerMetrics{MemTotalMB: 32768, Load: &protocol.MachineLoad{At: at, Sessions: sessions}}
		// The hub's clock is not the sample's: only the sample's own time moves the score.
		h.scoreSessionLoads("w1", size, m, at.Add(time.Hour))
		return m
	}
	tracked := func() int {
		h.load.mu.Lock()
		defer h.load.mu.Unlock()
		return len(h.load.sessions["w1"])
	}
	idleT1 := protocol.SessionLoad{TaskID: "t1", CPUPercent: 0, RSSMB: 256, Procs: 1}

	// First sample: busy build task + idle chat + observed session.
	got := sample(t0,
		protocol.SessionLoad{TaskID: "t1", CPUPercent: 1440, RSSMB: 2048, Procs: 12},
		protocol.SessionLoad{ChatID: "c1", CPUPercent: 0.4, RSSMB: 256, Procs: 1},
		protocol.SessionLoad{ExternalID: "ext1", CPUPercent: 10, RSSMB: 16384, Procs: 2},
	).Load.Sessions
	if s := got[0]; s.Score != 0.9 || s.Cause != protocol.SessionLoadCauseCPU {
		t.Fatalf("busy task = %+v, want score 0.9 cpu", s)
	}
	if s := got[1]; s.Score >= 0.02 || s.Cause != protocol.SessionLoadCauseMem {
		t.Fatalf("idle chat = %+v, want tiny mem score", s)
	}
	if s := got[2]; s.Score != 0.5 || s.Cause != protocol.SessionLoadCauseMem {
		t.Fatalf("observed mem hog = %+v, want score 0.5 mem", s)
	}

	// A heartbeat that repeats the sample (the sampler is slower than the heartbeat while
	// the machine idles) does not move the score.
	if sc := sample(t0, idleT1).Load.Sessions[0].Score; sc != 0.9 {
		t.Fatalf("repeated sample decayed the score to %v, want 0.9", sc)
	}

	// 12 seconds later (one SessionLoadTauDown): idle t1 is below medium; c1 and ext1 are pruned.
	if sc := sample(t0.Add(12*time.Second), idleT1).Load.Sessions[0].Score; sc >= capacity.LoadMediumAt || sc <= 0.25 {
		t.Fatalf("after 12s decay score = %v, want between 0.25 and %v", sc, capacity.LoadMediumAt)
	}
	if n := tracked(); n != 1 {
		t.Fatalf("pruned session map has %d entries, want 1", n)
	}

	// An idle session's score reaches its raw share (rounding does not hold it above).
	at := t0.Add(12 * time.Second)
	var last float64
	for range 60 {
		at = at.Add(5 * time.Second)
		last = sample(at, idleT1).Load.Sessions[0].Score
	}
	if want := 0.008; last != want {
		t.Fatalf("idle score settled at %v, want %v", last, want)
	}

	// The machine's clock set back an hour: the score follows the new sample at once
	// rather than holding the old one until the clock catches up.
	busy := protocol.SessionLoad{TaskID: "t1", CPUPercent: 800, RSSMB: 256, Procs: 4}
	back := at.Add(-time.Hour)
	if sc := sample(back, busy).Load.Sessions[0].Score; sc != 0.5 {
		t.Fatalf("score after a backward clock step = %v, want 0.5", sc)
	}
	if sc := sample(back.Add(5*time.Second), idleT1).Load.Sessions[0].Score; sc >= 0.5 || sc <= 0.008 {
		t.Fatalf("score 5s after the step = %v, want decaying from 0.5", sc)
	}

	// Unknown machine size: no share to compute, so no score rather than a division by zero.
	unknown := &protocol.WorkerMetrics{Load: &protocol.MachineLoad{At: t0, Sessions: []protocol.SessionLoad{{ChatID: "c9", CPUPercent: 400, RSSMB: 2048}}}}
	h.scoreSessionLoads("w2", machineSize{}, unknown, t0)
	if s := unknown.Load.Sessions[0]; s.Score != 0 {
		t.Fatalf("score without machine size = %v, want 0", s.Score)
	}

	// A heartbeat without sessions drops the machine's state; so does forgetLoad.
	sample(back.Add(10 * time.Second))
	if n := tracked(); n != 0 {
		t.Fatalf("%d sessions tracked after a heartbeat without sessions, want 0", n)
	}
	sample(back.Add(15*time.Second), idleT1)
	h.forgetLoad("w1")
	if n := tracked(); n != 0 {
		t.Fatal("forgetLoad did not clear per-session state")
	}
}

// The metrics a heartbeat leaves on the hub (what fleet updates and GET /api/fleet serve)
// already carry each session's score, from the machine size of the daemon's hello and
// then of its later facts.
func TestHeartbeatScoresSessionLoads(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	info := testWorkerInfo("w1", "box")
	cores, ramMB := info.Facts.CPUCores, info.Facts.RAMTotalMB
	if cores <= 0 || ramMB == 0 {
		t.Fatalf("test facts carry no machine size: %+v", info.Facts)
	}
	fw := th.connectWorker(t, info, nil, "w1")
	beat := func(at time.Time) {
		fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{At: at, Metrics: &protocol.WorkerMetrics{
			Load: &protocol.MachineLoad{At: at, Sessions: []protocol.SessionLoad{{ChatID: "c1", CPUPercent: float64(cores) * 50, RSSMB: 1, Procs: 1}}},
		}})
	}
	scoreIs := func(want float64) func() bool {
		return func() bool {
			m := th.h.WorkerMetrics("w1")
			if m == nil || m.Load == nil || len(m.Load.Sessions) != 1 {
				return false
			}
			s := m.Load.Sessions[0]
			return s.Score == want && s.Cause == protocol.SessionLoadCauseCPU
		}
	}
	at := time.Now().UTC()
	beat(at)
	waitFor(t, 3*time.Second, "session scored at half the machine", scoreIs(0.5))

	// The machine reports twice the cores: the same CPU is a quarter of it, and the score
	// (falling, so smoothed) is on its way there.
	facts := *info.Facts
	facts.CPUCores = cores * 2
	fw.send(protocol.MsgWorkerFacts, protocol.WorkerFactsPayload{Facts: facts})
	beat(at.Add(time.Hour))
	waitFor(t, 3*time.Second, "session scored against the new facts", scoreIs(0.25))
}
