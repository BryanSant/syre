package controller

import (
	"context"
	"encoding/json/v2"
	"math"
	"math/rand/v2"
	"net/http"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// meterBox is a machine for the meter tests: 16 threads, 32 GB, 800 MB survival reserve.
func meterBox(t *testing.T, cs *chatServer, os string, p protocol.MachinePolicy) store.Worker {
	t.Helper()
	ctx := context.Background()
	if err := cs.st.UpsertWorker(ctx, store.Worker{
		ID: "w1", Name: "box", HostGroup: "box", OS: os, Arch: "amd64",
		Agents: []string{"mock"}, Status: store.WorkerOnline, LastSeenAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	facts, _ := json.Marshal(protocol.MachineFacts{RAMTotalMB: 32768, CPUCores: 16, SurvivalReserveMB: 800})
	pol, _ := json.Marshal(p)
	w, _ := cs.st.GetWorker(ctx, "w1")
	w.FactsJSON = string(facts)
	if err := cs.st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.SetWorkerPolicy(ctx, "w1", string(pol)); err != nil {
		t.Fatal(err)
	}
	w, _ = cs.st.GetWorker(ctx, "w1")
	return w
}

func setMetrics(cs *chatServer, m *protocol.WorkerMetrics) {
	cs.h.mu.Lock()
	cs.h.workerMetrics["w1"] = m
	cs.h.mu.Unlock()
}

// gateHolds is what admission says about automatic work of unknown size on w with the
// load folded from m afresh (no smoothing history), as the views ask it.
func gateHolds(t *testing.T, cs *chatServer, w store.Worker, m *protocol.WorkerMetrics) bool {
	t.Helper()
	ctx := context.Background()
	cs.h.forgetLoad(w.ID)
	hr := cs.h.workerHeadroom(ctx, w)
	cs.h.updateLoadWithHeadroom(w.ID, m, hr, false, time.Now())
	if vi, _ := cs.h.policyViolation(withDryRun(ctx), w, "", 0, "", true); vi != nil {
		return true
	}
	adm := cs.h.workerAdmission(ctx, w, 0, capacity.UnknownTaskPeakMB, 0)
	switch adm.State {
	case fleetapi.AdmissionAccepting:
		return false
	case fleetapi.AdmissionHolding:
		return true
	case fleetapi.AdmissionPacing, fleetapi.AdmissionCoolingDown, fleetapi.AdmissionFull, fleetapi.AdmissionPaused, fleetapi.AdmissionOffline:
		t.Fatalf("unexpected admission %+v", adm)
	}
	t.Fatalf("unknown admission %+v", adm)
	return false
}

func anyFull(mm *fleetapi.MachineMeters) bool { return mm.CPU.Full || mm.Memory.Full || mm.Disk.Full }

// The meters say a resource is full exactly when the gate holds automatic work, and the
// limit sits where it starts holding: memory in the measured mode (launch reserve and the
// hold band), across the whole range of usage.
func TestMetersMemoryMatchAdmission(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	share := 75
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{SharePct: &share})
	ctx := context.Background()
	var crossed bool
	for used := uint64(4000); used <= 32768; used += 97 {
		m := &protocol.WorkerMetrics{CPUPercent: 10, LoadAvg: 1, MemTotalMB: 32768, MemUsedMB: used,
			DiskTotalGB: 500, DiskFreeGB: 200, Load: &protocol.MachineLoad{AgentRSSMB: 3000, AgentCPUPercent: 50}}
		setMetrics(cs, m)
		mm := cs.h.machineMeters(ctx, w)
		holds := gateHolds(t, cs, w, m)
		if mm.Memory.Full != holds || anyFull(mm) != holds {
			t.Fatalf("used %d: meters full %v (memory %+v), gate holds %v", used, anyFull(mm), mm.Memory, holds)
		}
		lim := mm.Memory.Limit
		if lim == nil {
			t.Fatalf("used %d: no memory limit", used)
		}
		if usedMB := mm.Memory.Agents + mm.Memory.Other; (usedMB > *lim+1) != holds {
			t.Fatalf("used %d: limit %.0f, gate holds %v", used, *lim, holds)
		}
		crossed = crossed || holds
		hr := cs.h.workerHeadroom(ctx, w)
		if want := float64(hr.SurvivalReserveMB + hr.PolicyReserveMB); mm.Memory.HeldBack != want {
			t.Fatalf("held back %.0f, want the gate's reserves %.0f", mm.Memory.HeldBack, want)
		}
		if mm.Memory.Agents != 3000 || mm.Memory.State != fleetapi.MeterOK {
			t.Fatalf("memory split: %+v", mm.Memory)
		}
	}
	if !crossed {
		t.Fatal("the sweep never reached the limit")
	}
}

// CPU in the measured mode: the hold band's CPU line.
func TestMetersCPUHoldBandMatchesAdmission(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{})
	ctx := context.Background()
	for pct := 0.0; pct <= 100; pct += 1.3 {
		m := &protocol.WorkerMetrics{CPUPercent: pct, LoadAvg: 1, MemTotalMB: 32768, MemUsedMB: 4000,
			Load: &protocol.MachineLoad{AgentCPUPercent: 200}}
		setMetrics(cs, m)
		mm := cs.h.machineMeters(ctx, w)
		if holds := gateHolds(t, cs, w, m); mm.CPU.Full != holds {
			t.Fatalf("cpu %.1f%%: meter full %v, gate holds %v (%+v)", pct, mm.CPU.Full, holds, mm.CPU)
		}
		if mm.CPU.Limit == nil || *mm.CPU.Limit != HoldLoadThreshold*16 || mm.CPU.Rule != fleetapi.RuleHoldBand || mm.CPU.HeldBack != 0 {
			t.Fatalf("cpu limit: %+v", mm.CPU)
		}
	}
}

// The machine policy's own limits in the limits mode: reserve_cpu and max_loadavg on the
// load average, the RAM floor on available memory.
func TestMetersPolicyLimitsMatchCheck(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{Admission: protocol.AdmissionLimits,
		ReserveCPU: 4, MaxLoadAvg: 14, MinFreeRAMMB: 2000, ReserveRAMMB: 6000})
	ctx := context.Background()
	for la := 0.0; la <= 20; la += 0.7 {
		m := &protocol.WorkerMetrics{CPUPercent: la / 16 * 100, LoadAvg: la, MemTotalMB: 32768, MemUsedMB: 8000,
			Load: &protocol.MachineLoad{}}
		setMetrics(cs, m)
		mm := cs.h.machineMeters(ctx, w)
		if holds := gateHolds(t, cs, w, m); mm.CPU.Full != holds {
			t.Fatalf("loadavg %.1f: meter full %v, gate holds %v (%+v)", la, mm.CPU.Full, holds, mm.CPU)
		}
		if mm.CPU.HeldBack != 4 || mm.CPU.Rule != fleetapi.RuleReserveCPU {
			t.Fatalf("loadavg %.1f: reserve_cpu is the tighter rule: %+v", la, mm.CPU)
		}
	}
	for used := uint64(10000); used <= 32768; used += 113 {
		m := &protocol.WorkerMetrics{CPUPercent: 5, LoadAvg: 1, MemTotalMB: 32768, MemUsedMB: used, Load: &protocol.MachineLoad{}}
		setMetrics(cs, m)
		mm := cs.h.machineMeters(ctx, w)
		if holds := gateHolds(t, cs, w, m); mm.Memory.Full != holds {
			t.Fatalf("used %d: meter full %v, gate holds %v (%+v)", used, mm.Memory.Full, holds, mm.Memory)
		}
		if mm.Memory.HeldBack != 800+2000+6000 || mm.Memory.Rule != fleetapi.RuleFreeRAM || *mm.Memory.Limit != 32768-8800 {
			t.Fatalf("memory floor: %+v", mm.Memory)
		}
	}
	// A break-glass override lifting the RAM floor lifts it from the meter too.
	got := policy.Limits(workerPolicy(w), policy.State{CPUs: 16, SurvivalReserveMB: 800, Lifted: map[string]bool{policy.RuleFreeRAM: true}})
	if got.RAMFloorMB != 0 || got.ReservedCPU != 4 {
		t.Fatalf("lifted limits: %+v", got)
	}
}

// Windows has no load average, so the policy's load-average rules never hold work there:
// the CPU meter keeps nothing back for them and draws only the hold band.
func TestMetersWindowsHasNoLoadAverageRules(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "windows", protocol.MachinePolicy{ReserveCPU: 4, MaxLoadAvg: 2})
	setMetrics(cs, &protocol.WorkerMetrics{CPUPercent: 50, MemTotalMB: 32768, MemUsedMB: 4000, Load: &protocol.MachineLoad{}})
	mm := cs.h.machineMeters(context.Background(), w)
	if mm.CPU.HeldBack != 0 || mm.CPU.Rule != fleetapi.RuleHoldBand || mm.CPU.Full || mm.CPU.Room != 0.7*16-8 {
		t.Fatalf("windows cpu: %+v", mm.CPU)
	}
}

// Disk: the survival floor, in either admission mode; Syre's own files are the agents'
// part once syred has walked them.
func TestMetersDiskMatchAdmission(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{Admission: protocol.AdmissionLimits})
	ctx := context.Background()
	syre := uint64(40 * 1024)
	for free := uint64(0); free <= 20; free++ {
		m := &protocol.WorkerMetrics{CPUPercent: 5, MemTotalMB: 32768, MemUsedMB: 4000, DiskTotalGB: 500, DiskFreeGB: free,
			SyreDiskMB: &syre, SyreDiskPartial: true, Load: &protocol.MachineLoad{}}
		setMetrics(cs, m)
		mm := cs.h.machineMeters(ctx, w)
		if holds := gateHolds(t, cs, w, m); mm.Disk.Full != holds {
			t.Fatalf("free %d GB: meter full %v, gate holds %v", free, mm.Disk.Full, holds)
		}
		d := mm.Disk
		if *d.Limit != (500-capacity.DiskSurvivalReserveGB)*1024 || d.HeldBack != capacity.DiskSurvivalReserveGB*1024 ||
			d.Agents != 40*1024 || !d.AgentsPartial || d.State != fleetapi.MeterOK || d.Rule != fleetapi.RuleDiskReserve {
			t.Fatalf("free %d GB: %+v", free, d)
		}
	}
}

// What is not known yet is said so, per resource, never drawn as zero.
func TestMetersMissingData(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{})
	ctx := context.Background()
	mm := cs.h.machineMeters(ctx, w)
	if mm.CPU.State != fleetapi.MeterNoData || mm.Memory.State != fleetapi.MeterNoData || mm.Disk.State != fleetapi.MeterNoData {
		t.Fatalf("no heartbeat: %+v", mm)
	}
	// A heartbeat before the first process sample and the first disk walk.
	setMetrics(cs, &protocol.WorkerMetrics{CPUPercent: 25, MemTotalMB: 32768, MemUsedMB: 9000, DiskTotalGB: 500, DiskFreeGB: 100})
	mm = cs.h.machineMeters(ctx, w)
	for name, r := range map[string]fleetapi.ResourceMeter{"cpu": mm.CPU, "memory": mm.Memory, "disk": mm.Disk} {
		if r.State != fleetapi.MeterUnsplit || r.Agents != 0 || r.Other == 0 {
			t.Fatalf("%s before its split: %+v", name, r)
		}
	}
}

// The policy editor's preview is the same computation with the draft policy.
func TestMetersPreviewUsesTheDraftPolicy(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{})
	setMetrics(cs, &protocol.WorkerMetrics{CPUPercent: 25, MemTotalMB: 32768, MemUsedMB: 9000, Load: &protocol.MachineLoad{}})
	half := 50
	code, body := cs.api(t, http.MethodPost, "/api/workers/w1/meters/preview", protocol.MachinePolicy{SharePct: &half})
	if code != http.StatusOK {
		t.Fatalf("preview: %d %s", code, body)
	}
	var got fleetapi.MachineMeters
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	draft := w
	raw, _ := json.Marshal(protocol.MachinePolicy{SharePct: &half})
	draft.PolicyJSON = string(raw)
	want := cs.h.machineMeters(context.Background(), draft)
	saved := cs.h.machineMeters(context.Background(), w)
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) || got.Memory.HeldBack == saved.Memory.HeldBack {
		t.Fatalf("preview %+v, want %+v (saved %+v)", got.Memory, want.Memory, saved.Memory)
	}
	if want.Memory.HeldBack != 800+float64(policy.EffectiveReserveRAMMB(&protocol.MachinePolicy{SharePct: &half}, 32768, 800, -1)) {
		t.Fatalf("share 50%% holds back %+v", want.Memory)
	}
	if code, _ := cs.api(t, http.MethodPost, "/api/workers/w1/meters/preview", protocol.MachinePolicy{MaxSessions: -1}); code != http.StatusBadRequest {
		t.Fatalf("invalid draft: %d", code)
	}
}

// capacity.MemHoldHeadroomMB is capacity.MemPressure's inverse at the hold band's line, with and without swap.
func TestMemHoldHeadroomInvertsMemPressure(t *testing.T) {
	t.Parallel()
	for _, m := range []*protocol.WorkerMetrics{
		{MemTotalMB: 32768}, {MemTotalMB: 8192}, {MemTotalMB: 16384, SwapTotalMB: 4096, SwapUsedMB: 1024},
		{MemTotalMB: 16384, SwapTotalMB: 4096, SwapUsedMB: 4096},
	} {
		h := capacity.MemHoldHeadroomMB(HoldLoadThreshold, m)
		if capacity.MemPressure(h-1, m) < HoldLoadThreshold || capacity.MemPressure(h+1, m) >= HoldLoadThreshold {
			t.Fatalf("%+v: line %.0f: below %.3f above %.3f", m, h, capacity.MemPressure(h-1, m), capacity.MemPressure(h+1, m))
		}
	}
}

// The agents' CPU is sampled apart from the machine's: on a busy machine it can read
// higher than the total it is part of. The meter's parts stay within the usage and none
// is negative (a negative part crashed the page that draws the meter).
func TestMetersAgentsAboveTheMachinesUsage(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := meterBox(t, cs, "linux", protocol.MachinePolicy{})
	setMetrics(cs, &protocol.WorkerMetrics{CPUPercent: 25, LoadAvg: 1, MemTotalMB: 32768, MemUsedMB: 4000,
		Load: &protocol.MachineLoad{AgentCPUPercent: 900}})
	cpu := cs.h.machineMeters(context.Background(), w).CPU
	if cpu.Agents != 4 || cpu.Other != 0 || cpu.Agents+cpu.Other > cpu.Total {
		t.Fatalf("cpu meter: %+v, want agents 4 (all of the 25%% of 16 threads in use), other 0", cpu)
	}
}

// Whatever a machine reports, each meter the hub publishes is drawable: every amount is a
// number that is not negative, the usage and what is held back each fit in the total, and
// the limit lies on the meter. The samples are deliberately inconsistent (agents above
// the machine's usage, more used than there is, more free disk than disk).
func TestMetersAreDrawableForAnyReport(t *testing.T) {
	t.Parallel()
	policies := []protocol.MachinePolicy{
		{},
		{Admission: protocol.AdmissionLimits, ReserveCPU: 4, MaxLoadAvg: 14, MinFreeRAMMB: 2000, ReserveRAMMB: 6000},
		{Admission: protocol.AdmissionLimits, ReserveCPU: 64, MinFreeRAMMB: 1 << 20, ReserveRAMMB: 1 << 20},
	}
	for pi, pol := range policies {
		for _, os := range []string{"linux", "windows", "darwin"} {
			cs := newChatServer(t)
			w := meterBox(t, cs, os, pol)
			rng := rand.New(rand.NewPCG(uint64(pi), uint64(len(os))))
			for i := range 400 {
				m := &protocol.WorkerMetrics{
					CPUPercent: rng.Float64()*260 - 30, LoadAvg: rng.Float64()*80 - 5,
					MemTotalMB: 32768, MemUsedMB: rng.Uint64N(70000),
					DiskTotalGB: rng.Uint64N(600), DiskFreeGB: rng.Uint64N(900),
				}
				if i%7 == 0 {
					m.CPUPercent = math.NaN()
				}
				if i%3 != 0 {
					m.Load = &protocol.MachineLoad{AgentCPUPercent: rng.Float64()*4000 - 200, AgentRSSMB: rng.Uint64N(90000)}
				}
				if i%2 == 0 {
					syre := rng.Uint64N(900 * 1024)
					m.SyreDiskMB = &syre
				}
				setMetrics(cs, m)
				mm := cs.h.machineMeters(context.Background(), w)
				for name, rm := range map[string]fleetapi.ResourceMeter{"cpu": mm.CPU, "memory": mm.Memory, "disk": mm.Disk} {
					if why := undrawable(rm); why != "" {
						t.Fatalf("%s, policy %d, %s meter: %s\nmeter %+v\nreport %+v load %+v", os, pi, name, why, rm, *m, m.Load)
					}
				}
			}
		}
	}
}

// undrawable says what is wrong with rm's amounts ("" when it can be drawn).
func undrawable(rm fleetapi.ResourceMeter) string {
	amounts := map[string]float64{"total": rm.Total, "agents": rm.Agents, "other": rm.Other, "held_back": rm.HeldBack, "room": rm.Room}
	if rm.Limit != nil {
		amounts["limit"] = *rm.Limit
	}
	for k, v := range amounts {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return k + " is negative or not a number"
		}
	}
	// One rounding step of slack: each amount is rounded on its own.
	const slack = 0.2
	switch {
	case rm.Agents+rm.Other > rm.Total+slack:
		return "the usage is more than the total"
	case rm.HeldBack > rm.Total+slack:
		return "what is held back is more than the total"
	case rm.Limit != nil && *rm.Limit > rm.Total+slack:
		return "the limit is past the total"
	}
	return ""
}
