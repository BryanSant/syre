package controller

import (
	"math"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Machine load (SYR-RJ8P7, SYR-AFM5H): one smoothed 0..1 load score per machine and its
// dominant cause, from the heartbeat metrics and capacity.Headroom. The raw score is the
// maximum of its components (each 0..1):
//
//   - cpu:   CPU% / 100
//   - mem:   headroom-based memory pressure: maps effective RAM headroom (available minus
//     survival reserve, policy reserve, and expected growth) against a comfort threshold
//     clamp(total * 0.25, min(4096, total*0.45), 8192) MB with a gentle curve (^1.2),
//     raised by swap in use while headroom is below comfort
//   - gpu:   GPU utilization / 100, where the platform reports it
//   - disk:  1 when the root volume's free space is below the survival reserve (a floor,
//     not a gradient: free space above the reserve is not load)
//
// The raw score is smoothed with an asymmetric EWMA (fast attack LoadTauUp = 4 s with
// instant snap upward at >= LoadSnapAt, slow release LoadTauDown = 35 s) so spikes
// register immediately and cool down smoothly. A machine whose RAM or disk headroom is
// exhausted or that is in shed cooldown is never shown cooler than heavy. Levels:
// light < 0.4, medium 0.4–0.75, heavy > 0.75.

// LoadLevel is where a load score falls on the cool-to-hot spectrum.
type LoadLevel string

// Load levels and thresholds.
const (
	LoadLight  LoadLevel = "light"
	LoadMedium LoadLevel = "medium"
	LoadHeavy  LoadLevel = "heavy"

	LoadMediumAt = 0.4
	LoadHeavyAt  = 0.75
)

// LoadCause is the resource component that dominates a load score.
type LoadCause string

// Load causes, in the order a tie between components is broken.
const (
	LoadCauseCPU  LoadCause = "cpu"
	LoadCauseMem  LoadCause = "mem"
	LoadCauseGPU  LoadCause = "gpu"
	LoadCauseDisk LoadCause = "disk"
)

// loadCauses lists every LoadCause in tie-break order.
var loadCauses = []LoadCause{LoadCauseCPU, LoadCauseMem, LoadCauseGPU, LoadCauseDisk}

// Asymmetric EWMA time constants (SYR-AFM5H): fast attack on rising load, slow release
// on falling load, and instant snap upward at or above LoadSnapAt.
const (
	LoadTauUp   = 4 * time.Second
	LoadTauDown = 35 * time.Second
	LoadSnapAt  = 0.85
)

// WorkerLoad is a machine's load as shown in the fleet views.
type WorkerLoad struct {
	// Score is the smoothed 0..1 score; Raw the latest unsmoothed one.
	Score float64   `json:"score"`
	Raw   float64   `json:"raw"`
	Level LoadLevel `json:"level"`
	// Cause is the component that dominates the raw score.
	Cause LoadCause `json:"cause"`
	// Components are the latest 0..1 component values (absent when unknown).
	Components map[LoadCause]float64 `json:"components,omitempty"`
	// Full is set when the machine is at the session limit its user set (machine policy
	// max_sessions or a throttle).
	Full      bool      `json:"full,omitzero"`
	UpdatedAt time.Time `json:"updated_at"`

	// demand is the smoothed score without the "never cooler than heavy" floor (set
	// when demandKnown): what admission's hold band weighs. The floor shows conditions
	// the gate checks on their own (full, RAM saturated, cooling down); fed back into
	// the hold band it would keep a machine shut for a heartbeat or more after they end.
	demand      float64
	demandKnown bool
}

// holdScore is the load admission's hold band weighs.
func (l *WorkerLoad) holdScore() float64 {
	if l.demandKnown {
		return l.demand
	}
	return l.Score
}

// RawLoad is the unsmoothed score of components and its dominant cause (syred's tray
// computes its own machine's load with it).
func RawLoad(c map[LoadCause]float64) (float64, LoadCause) { return rawLoad(c) }

// LoadLevelOf maps a score to light / medium / heavy.
func LoadLevelOf(score float64) LoadLevel {
	switch {
	case score > LoadHeavyAt:
		return LoadHeavy
	case score >= LoadMediumAt:
		return LoadMedium
	default:
		return LoadLight
	}
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// comfortableHeadroomMB is the free RAM headroom above reserves at which memory pressure
// reaches 0: 25% of total RAM, clamped to [min(4096, 45% total), 8192] MB.
func comfortableHeadroomMB(totalMB uint64) float64 {
	total := float64(totalMB)
	low := math.Min(4096, total*0.45)
	c := total * 0.25
	if c < low {
		c = low
	}
	if c > 8192 {
		c = 8192
	}
	return c
}

// memCurve is the exponent of memory pressure's curve over the comfort threshold, and
// memSwapWeight how far swap in use (as a share of swap) pushes it while headroom is
// below comfort.
const (
	memCurve      = 1.2
	memSwapWeight = 0.5
)

// memPressure is the 0..1 memory component for headroomMB of RAM headroom on a machine
// reporting m (total memory and swap).
func memPressure(headroomMB float64, m *protocol.WorkerMetrics) float64 {
	comfort := comfortableHeadroomMB(m.MemTotalMB)
	var mem float64
	switch {
	case headroomMB <= 0:
		mem = 1
	case headroomMB >= comfort:
		mem = 0
	default:
		mem = math.Pow(clamp01(1-headroomMB/comfort), memCurve)
	}
	if headroomMB < comfort {
		// Swapping under tight headroom: push toward heavy by the share of swap in use.
		mem += swapShare(m) * memSwapWeight
	}
	return clamp01(mem)
}

func swapShare(m *protocol.WorkerMetrics) float64 {
	if m.SwapTotalMB == 0 || m.SwapUsedMB == 0 {
		return 0
	}
	return float64(m.SwapUsedMB) / float64(m.SwapTotalMB)
}

// memHoldHeadroomMB is the RAM headroom at or below which memPressure reaches score on a
// machine reporting m: memPressure's inverse, so the meters' memory limit is the hold
// band's own line (machine_meters.go).
func memHoldHeadroomMB(score float64, m *protocol.WorkerMetrics) float64 {
	comfort := comfortableHeadroomMB(m.MemTotalMB)
	need := score - swapShare(m)*memSwapWeight
	if need <= 0 {
		return comfort // any headroom below comfort is in the band
	}
	if need >= 1 {
		return 0 // only exhausted headroom reaches it
	}
	return comfort * (1 - math.Pow(need, 1/memCurve))
}

// LoadComponents computes the 0..1 resource components of one sample without hub headroom
// context (used by syred's tray and spool replay).
func LoadComponents(m *protocol.WorkerMetrics, cores int) map[LoadCause]float64 {
	return LoadComponentsWithHeadroom(m, nil, cores)
}

// LoadComponentsWithHeadroom computes the 0..1 resource components of one sample using
// the hub's capacity.Headroom when available, falling back to raw metrics.
func LoadComponentsWithHeadroom(m *protocol.WorkerMetrics, hr *capacity.Headroom, cores int) map[LoadCause]float64 {
	c := map[LoadCause]float64{}
	if m != nil {
		c[LoadCauseCPU] = clamp01(m.CPUPercent / 100)
		if m.MemTotalMB > 0 {
			var headroomMB float64
			if hr != nil {
				headroomMB = float64(hr.RAMMB)
			} else {
				headroomMB = float64(m.MemTotalMB) - float64(m.MemUsedMB)
			}
			c[LoadCauseMem] = memPressure(headroomMB, m)
		}
		if m.GPUPercent != nil {
			c[LoadCauseGPU] = clamp01(*m.GPUPercent / 100)
		}
	}
	// Disk is a floor, not a gradient: free space is not load, so it counts only when the
	// root volume is below the survival reserve, the same line the admission gate holds at
	// (capacity.Headroom.DiskFits).
	switch {
	case hr != nil && hr.DiskHeadroomGB != nil:
		if !hr.DiskFits() {
			c[LoadCauseDisk] = 1
		}
	case m != nil && m.DiskTotalGB > 0 && int(m.DiskFreeGB) < capacity.DiskSurvivalReserveGB:
		c[LoadCauseDisk] = 1
	}
	return c
}

// rawLoad is the maximum component and its name (ties: cpu, mem, gpu, disk).
func rawLoad(c map[LoadCause]float64) (float64, LoadCause) {
	best, cause := -1.0, LoadCauseCPU
	for _, k := range loadCauses {
		if v, ok := c[k]; ok && v > best {
			best, cause = v, k
		}
	}
	if best < 0 {
		best = 0
	}
	return best, cause
}

// SmoothLoad folds a raw sample into the previous smoothed score using an asymmetric
// EWMA over dt: fast attack (LoadTauUp) on rising load with an instant snap at or above
// LoadSnapAt, and slow release (LoadTauDown) on falling load.
func SmoothLoad(prev float64, hasPrev bool, raw float64, dt time.Duration) float64 {
	if !hasPrev || dt <= 0 {
		if hasPrev {
			return prev
		}
		return raw
	}
	if raw > prev && raw >= LoadSnapAt {
		return raw
	}
	tau := LoadTauDown
	if raw > prev {
		tau = LoadTauUp
	}
	alpha := 1 - math.Exp(-dt.Seconds()/tau.Seconds())
	return prev + alpha*(raw-prev)
}

type loadEntry struct {
	load WorkerLoad
	// demand is the smoothed score without the heavy floor (WorkerLoad.demand).
	demand float64
	at     time.Time
	// bucket accumulates the current 15-second history bucket (see load_history.go).
	bucket vitalsBucket
}

type loadState struct {
	mu      sync.Mutex
	workers map[string]loadEntry
	// pending holds finished history buckets until the next flush (load_history.go).
	pending []store.VitalsSample
}

// updateLoad folds a heartbeat into a worker's load without headroom context.
func (h *Hub) updateLoad(workerID string, m *protocol.WorkerMetrics, cores int, full bool, now time.Time, spoolSeq ...uint64) WorkerLoad {
	return h.updateLoadWithHeadroom(workerID, m, nil, cores, full, now, spoolSeq...)
}

// updateLoadWithHeadroom folds a heartbeat and its computed capacity.Headroom into a
// worker's load and returns it. The heartbeat's vitals and smoothed score are also folded
// into the worker's current history bucket; a finished bucket waits in pending for flush.
func (h *Hub) updateLoadWithHeadroom(workerID string, m *protocol.WorkerMetrics, hr *capacity.Headroom, cores int, full bool, now time.Time, spoolSeq ...uint64) WorkerLoad {
	var seq uint64
	if len(spoolSeq) > 0 {
		seq = spoolSeq[0]
	}
	comps := LoadComponentsWithHeadroom(m, hr, cores)
	raw, cause := rawLoad(comps)
	ramSaturated := (hr != nil && hr.RAMMB < capacity.SmallClassPeakMB) || comps[LoadCauseMem] >= 0.90
	diskSaturated := (hr != nil && !hr.DiskFits()) || comps[LoadCauseDisk] >= 1
	coolingDown := hr != nil && hr.ShedCooldownUntil != nil && now.Before(*hr.ShedCooldownUntil)
	if coolingDown && cause == LoadCauseCPU && comps[LoadCauseCPU] < LoadHeavyAt {
		cause = LoadCauseMem
	}
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	if h.load.workers == nil {
		h.load.workers = map[string]loadEntry{}
	}
	prev, had := h.load.workers[workerID]
	score := SmoothLoad(prev.load.Score, had, raw, now.Sub(prev.at))
	demand := math.Round(clamp01(SmoothLoad(prev.demand, had, raw, now.Sub(prev.at)))*1000) / 1000
	if (ramSaturated || diskSaturated || coolingDown) && score <= LoadHeavyAt {
		// Unschedulable due to resource exhaustion or shed cooldown: never cooler than heavy.
		score = math.Max(score, LoadHeavyAt+0.01)
	}
	score = math.Round(clamp01(score)*1000) / 1000
	wh := WorkerLoad{
		Score: score, Raw: math.Round(raw*1000) / 1000, Level: LoadLevelOf(score), Cause: cause,
		Components: comps, Full: full, UpdatedAt: now.UTC(), demand: demand, demandKnown: true,
	}
	bucket, finished := prev.bucket.add(now, m, score, cause)
	bucket.spoolSeq = max(bucket.spoolSeq, seq)
	h.load.workers[workerID] = loadEntry{load: wh, demand: demand, at: now, bucket: bucket}
	if finished.n > 0 {
		h.load.pending = append(h.load.pending, finished.sample(workerID))
	}
	return wh
}

// FleetLoad is the fleet's load on the machines' cool-to-hot spectrum (LoadLevelOf).
type FleetLoad struct {
	Score float64   `json:"score"`
	Level LoadLevel `json:"level"`
	Cause LoadCause `json:"cause,omitempty"`
}

// fleetLoadMachine is what one online machine contributes to the fleet's load.
type fleetLoadMachine struct {
	load *WorkerLoad
	// ramMB weighs its load: a machine with more memory takes more of the fleet's work.
	ramMB float64
	// paused: drained or paused by a directive; its load counts only when every online
	// machine is paused.
	paused bool
}

// fleetLoad is the fleet's load: the RAM-weighted mean of its online machines' smoothed
// loads (with one machine, exactly that machine's load), and its cause the component
// that weighs most. Paused machines count only when every online machine is paused. Like
// a machine's own load, it is never cooler than heavy while no online machine takes new
// work for want of room (blocked; all of them paused is not that). nil without load data.
func fleetLoad(machines []fleetLoadMachine, blocked bool) *FleetLoad {
	pool := make([]fleetLoadMachine, 0, len(machines))
	for _, m := range machines {
		if m.load != nil && !m.paused {
			pool = append(pool, m)
		}
	}
	if len(pool) == 0 {
		for _, m := range machines {
			if m.load != nil {
				pool = append(pool, m)
			}
		}
	}
	if len(pool) == 0 {
		return nil
	}
	var weightSum, scoreSum float64
	causeWeight := map[LoadCause]float64{}
	for _, m := range pool {
		w := m.ramMB
		if w <= 0 {
			w = 1
		}
		weightSum += w
		scoreSum += w * m.load.Score
		if m.load.Cause != "" {
			causeWeight[m.load.Cause] += w * m.load.Score
		}
	}
	score := scoreSum / weightSum
	if blocked && score <= LoadHeavyAt {
		score = LoadHeavyAt + 0.01
	}
	score = math.Round(clamp01(score)*1000) / 1000
	var cause LoadCause
	best := -1.0
	for _, c := range loadCauses {
		if cw, ok := causeWeight[c]; ok && cw > best {
			cause, best = c, cw
		}
	}
	return &FleetLoad{Score: score, Level: LoadLevelOf(score), Cause: cause}
}

// fleetLoadOf is fleetLoad over the fleet's status views and the count of each admission
// state among its online machines.
func fleetLoadOf(views []WorkerStatusView, states map[string]int, onlineCount int) *FleetLoad {
	machines := make([]fleetLoadMachine, 0, len(views))
	for _, v := range views {
		if v.Status != store.WorkerOnline {
			continue
		}
		m := fleetLoadMachine{load: v.Load, paused: v.Drained || (v.Admission != nil && v.Admission.State == AdmissionPaused)}
		switch {
		case v.Metrics != nil && v.Metrics.MemTotalMB > 0:
			m.ramMB = float64(v.Metrics.MemTotalMB)
		case v.Headroom != nil && v.Headroom.TotalRAMMB > 0:
			m.ramMB = float64(v.Headroom.TotalRAMMB)
		case v.Facts != nil && v.Facts.RAMTotalMB > 0:
			m.ramMB = float64(v.Facts.RAMTotalMB)
		}
		machines = append(machines, m)
	}
	blocked := onlineCount > 0 && states[AdmissionAccepting] == 0 && states[AdmissionPaused] < onlineCount
	return fleetLoad(machines, blocked)
}

// workerLoad returns a worker's latest load (nil before its first heartbeat).
func (h *Hub) workerLoad(workerID string) *WorkerLoad {
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	e, ok := h.load.workers[workerID]
	if !ok {
		return nil
	}
	wh := e.load
	return &wh
}

// forgetLoad drops a worker's load (disconnected or removed). Its in-progress history
// bucket still goes out with the next flush (dropped by the store if the machine is gone).
func (h *Hub) forgetLoad(workerID string) {
	h.load.mu.Lock()
	if e, ok := h.load.workers[workerID]; ok && e.bucket.n > 0 {
		h.load.pending = append(h.load.pending, e.bucket.sample(workerID))
	}
	delete(h.load.workers, workerID)
	h.load.mu.Unlock()
}
