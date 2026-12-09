package controller

import (
	"context"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
)

func TestAdmissionPacingAndBypass(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Tight host (32G total, 12G headroom < 50%): second launch within 60s enters pacing.
	tightHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 12000}
	lightLoad := &fleetapi.WorkerLoad{Score: 0.25, Cause: capacity.LoadCauseCPU}

	tr.recordLaunch("w1", 0, t0)
	adm := tr.evaluate("w1", 1, 4, tightHR, lightLoad, capacity.UnknownTaskPeakMB, "", t0.Add(20*time.Second))
	if adm.State != fleetapi.AdmissionPacing || adm.NextAdmitAt == nil {
		t.Fatalf("expected pacing during warmup, got %+v", adm)
	}

	// After pace window expires, machine accepts again.
	adm = tr.evaluate("w1", 1, 4, tightHR, lightLoad, capacity.UnknownTaskPeakMB, "", t0.Add(65*time.Second))
	if adm.State != fleetapi.AdmissionAccepting {
		t.Fatalf("expected accepting after pace window, got %+v", adm)
	}

	// Plenty of RAM (>50% free) + light load bypasses pacing.
	plentyHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000}
	adm = tr.evaluate("w1", 1, 4, plentyHR, lightLoad, capacity.UnknownTaskPeakMB, "", t0.Add(10*time.Second))
	if adm.State != fleetapi.AdmissionAccepting {
		t.Fatalf("expected pacing bypass with >50%% RAM free and light load, got %+v", adm)
	}
}

func TestAdmissionWatermarkHysteresisAndCooldown(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Hold band on load >= 0.70 even when RAM headroom still fits.
	hr := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 10000}
	adm := tr.evaluate("w1", 1, 4, hr, &fleetapi.WorkerLoad{Score: 0.72, Cause: capacity.LoadCauseCPU}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionHolding {
		t.Fatalf("load 0.72 should hold, got %+v", adm)
	}

	// Hold band on RAM headroom < launch reserve.
	lowHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 2048}
	adm = tr.evaluate("w1", 0, 4, lowHR, &fleetapi.WorkerLoad{Score: 0.30, Cause: capacity.LoadCauseMem}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionHolding {
		t.Fatalf("RAM headroom below 3072 MB reserve should hold, got %+v", adm)
	}

	// Hold band on disk free below survival reserve.
	lowDisk := -2
	lowDiskHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000, DiskFreeGB: 3, DiskTotalGB: 500, DiskHeadroomGB: &lowDisk}
	adm = tr.evaluate("w1", 0, 4, lowDiskHR, &fleetapi.WorkerLoad{Score: 0.10, Cause: capacity.LoadCauseCPU}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionHolding {
		t.Fatalf("low disk should hold, got %+v", adm)
	}

	// Shed cooldown takes precedence over everything.
	until := t0.Add(2 * time.Minute)
	coolHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000, ShedCooldownUntil: &until}
	adm = tr.evaluate("w1", 0, 4, coolHR, &fleetapi.WorkerLoad{Score: 0.10, Cause: capacity.LoadCauseCPU}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionCoolingDown || adm.CooldownUntil == nil {
		t.Fatalf("shed cooldown should return cooling_down, got %+v", adm)
	}

	// Explicit operator throttle limit (explicitCap > 0).
	adm = tr.evaluate("w1", 4, 4, hr, &fleetapi.WorkerLoad{Score: 0.20, Cause: capacity.LoadCauseCPU}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionFull {
		t.Fatalf("active == explicitCap should return full, got %+v", adm)
	}
	// With explicitCap == 0 (unbounded), load & headroom govern — 10 active on light load accepts.
	adm = tr.evaluate("w1", 10, 0, hr, &fleetapi.WorkerLoad{Score: 0.20, Cause: capacity.LoadCauseCPU}, capacity.UnknownTaskPeakMB, "", t0)
	if adm.State != fleetapi.AdmissionAccepting {
		t.Fatalf("unbounded machine with healthy load/headroom should accept, got %+v", adm)
	}
}

// A machine whose policy admits by its limits only takes work the RAM and load hold
// bands and the launch pace would hold; its cap, the disk floor and a shed's cooldown
// still hold it.
func TestAdmissionLimitsModeSkipsTheEstimates(t *testing.T) {
	t.Parallel()
	var tr admissionTracker
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	limits := protocol.AdmissionLimits
	hot := &fleetapi.WorkerLoad{Score: 0.95, Cause: capacity.LoadCauseCPU}
	tr.recordLaunch("w1", 0, t0)
	for name, hr := range map[string]*capacity.Headroom{
		"RAM headroom below the launch reserve": {TotalRAMMB: 7168, RAMMB: 100},
		"tight headroom inside the pace window": {TotalRAMMB: 32768, RAMMB: 12000},
	} {
		if adm := tr.evaluate("w1", 1, 4, hr, hot, capacity.UnknownTaskPeakMB, protocol.AdmissionMeasured, t0.Add(time.Second)); adm.State == fleetapi.AdmissionAccepting {
			t.Fatalf("%s, load %.2f: measured admission accepted", name, hot.Score)
		}
		if adm := tr.evaluate("w1", 1, 4, hr, hot, capacity.UnknownTaskPeakMB, limits, t0.Add(time.Second)); adm.State != fleetapi.AdmissionAccepting {
			t.Fatalf("%s, load %.2f: admission by limits gave %+v, want accepting", name, hot.Score, adm)
		}
	}

	hr := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000}
	if adm := tr.evaluate("w1", 4, 4, hr, hot, capacity.UnknownTaskPeakMB, limits, t0); adm.State != fleetapi.AdmissionFull {
		t.Fatalf("at its cap: %+v, want full", adm)
	}
	lowDisk := -2
	diskHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000, DiskFreeGB: 3, DiskTotalGB: 500, DiskHeadroomGB: &lowDisk}
	if adm := tr.evaluate("w1", 0, 4, diskHR, nil, capacity.UnknownTaskPeakMB, limits, t0); adm.State != fleetapi.AdmissionHolding {
		t.Fatalf("disk below its floor: %+v, want holding", adm)
	}
	until := t0.Add(time.Minute)
	coolHR := &capacity.Headroom{TotalRAMMB: 32768, RAMMB: 20000, ShedCooldownUntil: &until}
	if adm := tr.evaluate("w1", 0, 4, coolHR, nil, capacity.UnknownTaskPeakMB, limits, t0); adm.State != fleetapi.AdmissionCoolingDown {
		t.Fatalf("cooling down after a shed: %+v, want cooling_down", adm)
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

// pacedWorker connects a fake syred whose headroom is tight enough to pace a second
// launch (less than half its RAM free once one launch is reserved, more than a launch
// reserve), on a hub whose pace window is window.
func pacedWorker(t *testing.T, window time.Duration) (*testHub, *fakeWorker) {
	t.Helper()
	th := newTestHub(t)
	th.h.admission.mu.Lock()
	th.h.admission.paceWindow = window
	th.h.admission.mu.Unlock()
	fw := th.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	hb := testHeartbeat(testMachineFacts(), nil)
	hb.Metrics.MemUsedMB = 30000
	fw.send(protocol.MsgWorkerHeartbeat, hb)
	waitFor(t, 3*time.Second, "tight headroom", func() bool {
		m := th.h.WorkerMetrics("w1")
		return m != nil && m.MemUsedMB == 30000
	})
	return th, fw
}

// firstStart is the task one of two queued tasks a pass started, and the other one.
func firstStart(t *testing.T, fw *fakeWorker, a, b string) (string, string) {
	t.Helper()
	p, err := protocol.DecodePayload[protocol.TaskStartPayload](fw.expect(protocol.MsgTaskStart, 3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	switch p.TaskID {
	case a:
		return a, b
	case b:
		return b, a
	}
	t.Fatalf("unexpected task.start %s", p.TaskID)
	return "", ""
}

// A queued task the pace window refused is placed when the window ends, with no other
// event to run the scheduler (SCHED-01).
func TestPacedTaskDispatchedWhenPaceWindowEnds(t *testing.T) {
	t.Parallel()
	const window = 400 * time.Millisecond
	th, fw := pacedWorker(t, window)
	createQueuedTask(t, th.st, "t-first", fleetapi.WorkerSelector{}, false)
	createQueuedTask(t, th.st, "t-second", fleetapi.WorkerSelector{}, false)
	start := time.Now()
	th.h.SchedulePending(context.Background())
	_, second := firstStart(t, fw, "t-first", "t-second")
	if got := mustTask(t, th.st, second); got.Status != protocol.TaskStatusQueued {
		t.Fatalf("second task status %s inside the pace window, want queued", got.Status)
	}
	expectTaskStarts(t, fw, second)
	if waited := time.Since(start); waited < window {
		t.Fatalf("second task placed after %s, inside the %s pace window", waited, window)
	}
}

// A queued task paced on a machine whose headroom looked tight is placed as soon as a
// heartbeat measures room for it, without waiting out the window.
func TestPacedTaskDispatchedWhenHeartbeatShowsRoom(t *testing.T) {
	t.Parallel()
	th, fw := pacedWorker(t, time.Hour)
	createQueuedTask(t, th.st, "t-first", fleetapi.WorkerSelector{}, false)
	createQueuedTask(t, th.st, "t-second", fleetapi.WorkerSelector{}, false)
	th.h.SchedulePending(context.Background())
	first, second := firstStart(t, fw, "t-first", "t-second")
	if got := fw.drain(protocol.MsgTaskStart, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("paced machine received %d more tasks", len(got))
	}
	hb := testHeartbeat(testMachineFacts(), []protocol.ActiveTaskInfo{{TaskID: first}})
	fw.send(protocol.MsgWorkerHeartbeat, hb)
	expectTaskStarts(t, fw, second)
}
