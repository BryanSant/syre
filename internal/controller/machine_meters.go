package controller

import (
	"context"
	"encoding/json/v2"
	"math"
	"net/http"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Machine meters: per resource (CPU, memory, disk) what Syre's agents use, what other
// programs use, what admission keeps back for the user, and the admission limit, the
// usage at which new automatic work waits. They are computed here, once, from the values
// and functions the gate decides with (policy.Limits, capacity.Headroom, the hold band's
// thresholds, the launch reserve), so the web draws the gate's own numbers and never
// re-derives admission math.

// MeterState is how much of a meter is known.
type MeterState string

const (
	// MeterOK: usage and the agents' share of it are known.
	MeterOK MeterState = "ok"
	// MeterUnsplit: usage is known, the agents' share is not reported yet (no process
	// sample yet; for disk, no walk of Syre's files yet). Other holds all of the usage.
	MeterUnsplit MeterState = "unsplit"
	// MeterNoData: nothing is known yet (no heartbeat, or the platform reports nothing).
	MeterNoData MeterState = "no_data"
)

// MeterUnit is the unit of a meter's amounts.
type MeterUnit string

const (
	// MeterThreads: CPU hardware threads (cores as the OS counts them).
	MeterThreads MeterUnit = "threads"
	// MeterMB: megabytes (memory, disk).
	MeterMB MeterUnit = "mb"
)

// MeterRule is the admission rule that sets a meter's limit.
type MeterRule string

const (
	// RuleHoldBand: the load hold band (HoldLoadThreshold) on this resource's component.
	RuleHoldBand MeterRule = "hold_band"
	// RuleLaunchReserve: RAM headroom must cover the next launch's reserve.
	RuleLaunchReserve MeterRule = "launch_reserve"
	// RuleMaxLoadAvg: the machine policy's max_loadavg (compares the load average).
	RuleMaxLoadAvg MeterRule = "max_loadavg"
	// RuleReserveCPU: the machine policy's reserve_cpu (compares the load average).
	RuleReserveCPU MeterRule = "reserve_cpu"
	// RuleFreeRAM: the survival reserve plus the policy's min free and reserved RAM.
	RuleFreeRAM MeterRule = "min_free_ram"
	// RuleDiskReserve: the disk survival reserve (capacity.DiskSurvivalReserveGB).
	RuleDiskReserve MeterRule = "disk_reserve"
)

// ResourceMeter is one resource's meter. Agents + Other is the usage; the free part is
// what is left of Total after the usage and HeldBack.
type ResourceMeter struct {
	State MeterState `json:"state"`
	Unit  MeterUnit  `json:"unit"`
	Total float64    `json:"total"`
	// Agents is what Syre's agents (their sessions, syred and its helpers; for disk,
	// Syre's own files) use; Other everything else.
	Agents float64 `json:"agents"`
	Other  float64 `json:"other"`
	// AgentsPartial: Agents is a lower bound (the disk walk ran out of its budget).
	AgentsPartial bool `json:"agents_partial,omitzero"`
	// HeldBack is what admission keeps for the user and the OS (reserves, the Syre
	// Share), drawn at the right end of the meter.
	HeldBack float64 `json:"held_back"`
	// Limit is the usage at which new automatic work waits (nil: no rule limits this
	// resource), set by Rule. For a rule on the load average it is the usage plus the
	// room that rule leaves, so Limit − usage is always the room.
	Limit *float64  `json:"limit,omitzero"`
	Rule  MeterRule `json:"rule,omitempty"`
	// Room is how much more usage new work has before it waits (no limit: what is free).
	Room float64 `json:"room"`
	// Full: usage is past a rule's line, so that rule holds new automatic work (the hold
	// band weighs the smoothed load score, so it closes and reopens a few seconds after
	// the component crosses its line).
	Full bool `json:"full,omitzero"`
}

// MachineMeters are a machine's three meters.
type MachineMeters struct {
	CPU    ResourceMeter `json:"cpu"`
	Memory ResourceMeter `json:"memory"`
	Disk   ResourceMeter `json:"disk"`
}

// meterInputs is what the meters are computed from: the gate's own inputs.
type meterInputs struct {
	m *protocol.WorkerMetrics
	// cores is the hardware thread count (facts).
	cores int
	// loadAvg says the platform reports a load average (not Windows): the policy's
	// load-average rules can hold work only then.
	loadAvg bool
	// hr is the headroom the gate weighs (workerHeadroom; nil without memory figures).
	hr *capacity.Headroom
	// lim are the policy's limits (policy.Limits, overrides' lifts applied).
	lim policy.ResourceLimits
	// mode is the policy's admission mode; launchMB the launch reserve the views ask
	// admission about (capacity.UnknownTaskPeakMB, as machineAdmission does).
	mode     protocol.AdmissionMode
	launchMB int
}

// meterRule is one rule's verdict on a resource: the room it leaves (negative: over)
// and whether it holds new work now (its own comparison, exactly as the gate makes it).
type meterRule struct {
	rule MeterRule
	room float64
	full bool
}

// machineMeters are w's meters now, from what the gate weighs for automatic work of
// unknown size (the same question machineAdmission asks for the views).
func (h *Hub) machineMeters(ctx context.Context, w store.Worker) *MachineMeters {
	mm := computeMeters(h.meterInputs(ctx, w))
	return &mm
}

func (h *Hub) meterInputs(ctx context.Context, w store.Worker) meterInputs {
	in := meterInputs{
		m:        h.WorkerMetrics(w.ID),
		loadAvg:  w.OS != "windows",
		hr:       h.workerHeadroom(ctx, w),
		launchMB: capacity.UnknownTaskPeakMB,
	}
	st := h.policyState(w, "", 0)
	in.cores = st.CPUs
	if l, ok := h.policyLifts(ctx, h.directiveClock())[w.ID]; ok {
		st.Lifted = l.rules
	}
	if p := workerPolicy(w); p != nil {
		in.lim = policy.Limits(p, st)
		in.mode = p.Admission
	}
	return in
}

// computeMeters builds the three meters from in.
func computeMeters(in meterInputs) MachineMeters {
	return MachineMeters{CPU: cpuMeter(in), Memory: memoryMeter(in), Disk: diskMeter(in)}
}

func cpuMeter(in meterInputs) ResourceMeter {
	rm := ResourceMeter{State: MeterNoData, Unit: MeterThreads}
	m := in.m
	if m == nil || in.cores <= 0 {
		return rm
	}
	cores := float64(in.cores)
	used := clampTo(m.CPUPercent/100*cores, cores)
	rm.Total = cores
	splitMeter(&rm, used, agentCPU(m, cores))
	var rules []meterRule
	if in.mode != protocol.AdmissionLimits {
		// The hold band's CPU component is CPUPercent/100 (capacity.LoadComponents).
		rules = append(rules, meterRule{rule: RuleHoldBand, room: HoldLoadThreshold*cores - used,
			full: capacity.Clamp01(m.CPUPercent/100) >= HoldLoadThreshold})
	}
	if in.loadAvg {
		if in.lim.MaxLoadAvg > 0 {
			rules = append(rules, meterRule{rule: RuleMaxLoadAvg, room: in.lim.MaxLoadAvg - m.LoadAvg,
				full: m.LoadAvg > in.lim.MaxLoadAvg})
		}
		if in.lim.ReservedCPU > 0 {
			rm.HeldBack = min(in.lim.ReservedCPU, cores)
			rules = append(rules, meterRule{rule: RuleReserveCPU, room: in.lim.LoadAvgCeiling - m.LoadAvg,
				full: m.LoadAvg > in.lim.LoadAvgCeiling})
		}
	}
	limitMeter(&rm, rules, 1)
	return rm
}

// agentCPU is the agents' CPU in threads (nil before the first process sample).
func agentCPU(m *protocol.WorkerMetrics, cores float64) *float64 {
	if m.Load == nil {
		return nil
	}
	v := clampTo(m.Load.AgentCPUPercent/100, cores)
	return &v
}

func memoryMeter(in meterInputs) ResourceMeter {
	rm := ResourceMeter{State: MeterNoData, Unit: MeterMB}
	m := in.m
	if m == nil || m.MemTotalMB == 0 {
		return rm
	}
	total := float64(m.MemTotalMB)
	used := clampTo(float64(m.MemUsedMB), total)
	avail := float64(int(m.MemTotalMB) - int(m.MemUsedMB))
	rm.Total = total
	var agents *float64
	if m.Load != nil {
		a := clampTo(float64(m.Load.AgentRSSMB), used)
		agents = &a
	}
	splitMeter(&rm, used, agents)
	var rules []meterRule
	if in.lim.RAMFloorMB > 0 {
		rm.HeldBack = float64(in.lim.RAMFloorMB)
		rules = append(rules, meterRule{rule: RuleFreeRAM, room: avail - float64(in.lim.RAMFloorMB),
			full: avail < float64(in.lim.RAMFloorMB)})
	}
	if in.mode != protocol.AdmissionLimits && in.hr != nil {
		hr := in.hr
		rm.HeldBack = max(rm.HeldBack, float64(hr.SurvivalReserveMB+hr.PolicyReserveMB))
		headroom := float64(hr.RAMMB)
		rules = append(rules,
			meterRule{rule: RuleLaunchReserve, room: headroom - float64(in.launchMB), full: hr.RAMMB < in.launchMB},
			meterRule{rule: RuleHoldBand, room: headroom - capacity.MemHoldHeadroomMB(HoldLoadThreshold, m),
				full: capacity.MemPressure(headroom, m) >= HoldLoadThreshold})
	}
	rm.HeldBack = clampTo(rm.HeldBack, total)
	limitMeter(&rm, rules, 0)
	return rm
}

func diskMeter(in meterInputs) ResourceMeter {
	rm := ResourceMeter{State: MeterNoData, Unit: MeterMB}
	m := in.m
	totalGB, freeGB := 0, 0
	switch {
	case in.hr != nil && in.hr.DiskTotalGB > 0:
		totalGB, freeGB = in.hr.DiskTotalGB, in.hr.DiskFreeGB
	case m != nil && m.DiskTotalGB > 0:
		totalGB, freeGB = int(m.DiskTotalGB), int(m.DiskFreeGB)
	}
	if totalGB <= 0 {
		return rm
	}
	total := float64(totalGB) * 1024
	used := clampTo(float64(totalGB-freeGB)*1024, total)
	rm.Total = total
	var agents *float64
	if m != nil && m.SyreDiskMB != nil {
		a := clampTo(float64(*m.SyreDiskMB), used)
		agents = &a
		rm.AgentsPartial = m.SyreDiskPartial
	}
	splitMeter(&rm, used, agents)
	var rules []meterRule
	// The disk floor holds automatic work in either admission mode, on the headroom the
	// gate weighs (admissionTracker.evaluate: Headroom.DiskFits).
	if in.hr != nil && in.hr.DiskHeadroomGB != nil {
		headroomGB := *in.hr.DiskHeadroomGB
		rm.HeldBack = clampTo(float64(freeGB-headroomGB)*1024, total)
		rules = append(rules, meterRule{rule: RuleDiskReserve, room: float64(headroomGB) * 1024, full: !in.hr.DiskFits()})
	}
	limitMeter(&rm, rules, 0)
	return rm
}

// splitMeter sets rm's usage: agents of it when known (State ok), else all of it as
// other (State unsplit).
func splitMeter(rm *ResourceMeter, used float64, agents *float64) {
	if agents == nil {
		rm.State, rm.Other = MeterUnsplit, used
		return
	}
	rm.State, rm.Agents, rm.Other = MeterOK, *agents, used-*agents
}

// limitMeter sets rm's limit, room and fullness from the rules (the tightest sets the
// limit; any that holds work makes the meter full), rounding amounts to places decimals.
func limitMeter(rm *ResourceMeter, rules []meterRule, places int) {
	used := rm.Agents + rm.Other
	if len(rules) == 0 {
		rm.Room = max(0, rm.Total-used-rm.HeldBack)
	} else {
		best := rules[0]
		for _, r := range rules {
			if r.room < best.room {
				best = r
			}
			rm.Full = rm.Full || r.full
		}
		lim := roundTo(min(max(used+best.room, 0), rm.Total), places)
		rm.Limit, rm.Rule, rm.Room = &lim, best.rule, max(0, best.room)
	}
	rm.Total, rm.Agents, rm.Other = roundTo(rm.Total, places), roundTo(rm.Agents, places), roundTo(rm.Other, places)
	rm.HeldBack, rm.Room = roundTo(rm.HeldBack, places), roundTo(rm.Room, places)
}

func clampTo(v, hi float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	return min(v, hi)
}

func roundTo(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

// handleMetersPreview answers what a machine's meters would be under the policy in the
// body (the policy editor's preview, before it is saved): the same computation with the
// draft policy in place of the saved one.
func (s *Server) handleMetersPreview(w http.ResponseWriter, r *http.Request) {
	wk, err := s.store.GetWorker(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var draft protocol.MachinePolicy
	if !hubapi.DecodeJSON(w, r, &draft) {
		return
	}
	if err := policy.Validate(&draft); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	raw, err := json.Marshal(draft, protocol.JSONOptions)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	wk.PolicyJSON = string(raw)
	hubapi.WriteJSON(w, http.StatusOK, s.hub.machineMeters(r.Context(), wk))
}
