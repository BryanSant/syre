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

// Load levels and thresholds.
const (
	LoadLight  = "light"
	LoadMedium = "medium"
	LoadHeavy  = "heavy"

	LoadMediumAt = 0.4
	LoadHeavyAt  = 0.75
)

// Load causes.
const (
	LoadCauseCPU  = "cpu"
	LoadCauseMem  = "mem"
	LoadCauseGPU  = "gpu"
	LoadCauseDisk = "disk"
)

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
	Score float64 `json:"score"`
	Raw   float64 `json:"raw"`
	Level string  `json:"level"` // light | medium | heavy
	// Cause is the component that dominates the raw score: cpu, mem, gpu or disk.
	Cause string `json:"cause"`
	// Components are the latest 0..1 component values (absent when unknown).
	Components map[string]float64 `json:"components,omitempty"`
	// Full is set when the machine has reached its current concurrency ceiling.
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
func RawLoad(c map[string]float64) (float64, string) { return rawLoad(c) }

// LoadLevel maps a score to light / medium / heavy.
func LoadLevel(score float64) string {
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

// LoadComponents computes the 0..1 resource components of one sample without hub headroom
// context (used by syred's tray and spool replay).
func LoadComponents(m *protocol.WorkerMetrics, cores int) map[string]float64 {
	return LoadComponentsWithHeadroom(m, nil, cores)
}

// LoadComponentsWithHeadroom computes the 0..1 resource components of one sample using
// the hub's capacity.Headroom when available, falling back to raw metrics.
func LoadComponentsWithHeadroom(m *protocol.WorkerMetrics, hr *capacity.Headroom, cores int) map[string]float64 {
	c := map[string]float64{}
	if m != nil {
		c[LoadCauseCPU] = clamp01(m.CPUPercent / 100)
		if m.MemTotalMB > 0 {
			comfort := comfortableHeadroomMB(m.MemTotalMB)
			var headroomMB float64
			if hr != nil {
				headroomMB = float64(hr.RAMMB)
			} else {
				headroomMB = float64(m.MemTotalMB) - float64(m.MemUsedMB)
			}
			var mem float64
			switch {
			case headroomMB <= 0:
				mem = 1
			case headroomMB >= comfort:
				mem = 0
			default:
				mem = math.Pow(clamp01(1-headroomMB/comfort), 1.2)
			}
			if m.SwapTotalMB > 0 && m.SwapUsedMB > 0 && headroomMB < comfort {
				// Swapping under tight headroom: push toward heavy by the share of swap in use.
				mem += float64(m.SwapUsedMB) / float64(m.SwapTotalMB) * 0.5
			}
			c[LoadCauseMem] = clamp01(mem)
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
func rawLoad(c map[string]float64) (float64, string) {
	best, cause := -1.0, LoadCauseCPU
	for _, k := range []string{LoadCauseCPU, LoadCauseMem, LoadCauseGPU, LoadCauseDisk} {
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
		Score: score, Raw: math.Round(raw*1000) / 1000, Level: LoadLevel(score), Cause: cause,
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
