package controller

import (
	"math"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Machine heat (SYR-RJ8P7, SYR-AFM5H): one smoothed 0..1 load score per machine and its
// dominant cause, from the heartbeat metrics and capacity.Headroom. The raw score is the
// maximum of its components (each 0..1):
//
//   - cpu:   CPU% / 100
//   - mem:   headroom-based memory pressure: maps effective RAM headroom (available minus
//     survival reserve, policy reserve, and expected growth) against a comfort threshold
//     clamp(total * 0.25, min(4096, total*0.45), 8192) MB with a gentle curve (^1.2),
//     raised by swap in use while headroom is below comfort
//   - gpu:   GPU utilization / 100, where the platform reports it
//   - slots: active tasks / max_concurrent; 1 when the concurrency ceiling is reached
//
// The raw score is smoothed with an asymmetric EWMA (fast attack HeatTauUp = 4 s with
// instant snap upward at >= HeatSnapAt, slow release HeatTauDown = 35 s) so spikes
// register immediately and cool down smoothly. A machine whose slots are full, whose RAM
// headroom cannot fit a small task, or that is in shed cooldown is never shown cooler
// than heavy. Levels: light < 0.4, medium 0.4–0.75, heavy > 0.75.

// Load levels and thresholds.
const (
	HeatCool = "light"
	HeatWarm = "medium"
	HeatHot  = "heavy"

	HeatWarmAt = 0.4
	HeatHotAt  = 0.75
)

// Heat causes.
const (
	HeatCauseCPU   = "cpu"
	HeatCauseMem   = "mem"
	HeatCauseGPU   = "gpu"
	HeatCauseSlots = "slots"
)

// Asymmetric EWMA time constants (SYR-AFM5H): fast attack on rising load, slow release
// on falling load, and instant snap upward at or above HeatSnapAt.
const (
	HeatTauUp   = 4 * time.Second
	HeatTauDown = 35 * time.Second
	HeatSnapAt  = 0.85
	// HeatTau is kept as an alias for HeatTauDown for callers/tests referencing it.
	HeatTau = HeatTauDown
)

// WorkerHeat is a machine's heat as shown in the fleet views.
type WorkerHeat struct {
	// Score is the smoothed 0..1 score; Raw the latest unsmoothed one.
	Score float64 `json:"score"`
	Raw   float64 `json:"raw"`
	Level string  `json:"level"` // cool | warm | hot
	// Cause is the component that dominates the raw score: cpu, mem, gpu or slots.
	Cause string `json:"cause"`
	// Components are the latest 0..1 component values (absent when unknown).
	Components map[string]float64 `json:"components,omitempty"`
	// Full is set when the scheduler considers the machine full (active >= max_concurrent).
	Full      bool      `json:"full,omitzero"`
	UpdatedAt time.Time `json:"updated_at"`
}

// HeatLevel maps a score to cool / warm / hot.
// RawHeat is the unsmoothed score of components and its dominant cause (syred's tray
// computes its own machine's heat with it).
func RawHeat(c map[string]float64) (float64, string) { return rawHeat(c) }

func HeatLevel(score float64) string {
	switch {
	case score > HeatHotAt:
		return HeatHot
	case score >= HeatWarmAt:
		return HeatWarm
	default:
		return HeatCool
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

// HeatComponents computes the 0..1 components of one sample without hub headroom context
// (used by syred's tray and spool replay).
func HeatComponents(m *protocol.WorkerMetrics, cores, active, maxConcurrent int) map[string]float64 {
	return HeatComponentsWithHeadroom(m, nil, cores, active, maxConcurrent)
}

// HeatComponentsWithHeadroom computes the 0..1 components of one sample using the hub's
// capacity.Headroom when available, falling back to available physical RAM from metrics.
func HeatComponentsWithHeadroom(m *protocol.WorkerMetrics, hr *capacity.Headroom, cores, active, maxConcurrent int) map[string]float64 {
	c := map[string]float64{}
	if m != nil {
		c[HeatCauseCPU] = clamp01(m.CPUPercent / 100)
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
			c[HeatCauseMem] = clamp01(mem)
		}
		if m.GPUPercent != nil {
			c[HeatCauseGPU] = clamp01(*m.GPUPercent / 100)
		}
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	c[HeatCauseSlots] = clamp01(float64(active) / float64(maxConcurrent))
	return c
}

// rawHeat is the maximum component and its name (ties: cpu, mem, gpu, slots).
func rawHeat(c map[string]float64) (float64, string) {
	best, cause := -1.0, HeatCauseCPU
	for _, k := range []string{HeatCauseCPU, HeatCauseMem, HeatCauseGPU, HeatCauseSlots} {
		if v, ok := c[k]; ok && v > best {
			best, cause = v, k
		}
	}
	if best < 0 {
		best = 0
	}
	return best, cause
}

// SmoothHeat folds a raw sample into the previous smoothed score using an asymmetric
// EWMA over dt: fast attack (HeatTauUp) on rising load with an instant snap at or above
// HeatSnapAt, and slow release (HeatTauDown) on falling load.
func SmoothHeat(prev float64, hasPrev bool, raw float64, dt time.Duration) float64 {
	if !hasPrev || dt <= 0 {
		if hasPrev {
			return prev
		}
		return raw
	}
	if raw > prev && raw >= HeatSnapAt {
		return raw
	}
	tau := HeatTauDown
	if raw > prev {
		tau = HeatTauUp
	}
	alpha := 1 - math.Exp(-dt.Seconds()/tau.Seconds())
	return prev + alpha*(raw-prev)
}

type heatEntry struct {
	heat WorkerHeat
	at   time.Time
	// bucket accumulates the current 15-second history bucket (see heat_history.go).
	bucket vitalsBucket
}

type heatState struct {
	mu      sync.Mutex
	workers map[string]heatEntry
	// pending holds finished history buckets until the next flush (heat_history.go).
	pending []store.VitalsSample
}

// updateHeat folds a heartbeat into a worker's heat without headroom context.
func (h *Hub) updateHeat(workerID string, m *protocol.WorkerMetrics, cores, active, maxConcurrent int, now time.Time, spoolSeq ...uint64) WorkerHeat {
	return h.updateHeatWithHeadroom(workerID, m, nil, cores, active, maxConcurrent, now, spoolSeq...)
}

// updateHeatWithHeadroom folds a heartbeat and its computed capacity.Headroom into a
// worker's heat and returns it. The heartbeat's vitals and smoothed score are also folded
// into the worker's current history bucket; a finished bucket waits in pending for flush.
func (h *Hub) updateHeatWithHeadroom(workerID string, m *protocol.WorkerMetrics, hr *capacity.Headroom, cores, active, maxConcurrent int, now time.Time, spoolSeq ...uint64) WorkerHeat {
	var seq uint64
	if len(spoolSeq) > 0 {
		seq = spoolSeq[0]
	}
	comps := HeatComponentsWithHeadroom(m, hr, cores, active, maxConcurrent)
	raw, cause := rawHeat(comps)
	full := comps[HeatCauseSlots] >= 1
	ramSaturated := (hr != nil && hr.RAMMB < capacity.SmallClassPeakMB) || comps[HeatCauseMem] >= 0.90
	coolingDown := hr != nil && hr.ShedCooldownUntil != nil && now.Before(*hr.ShedCooldownUntil)
	if coolingDown && cause == HeatCauseCPU && comps[HeatCauseCPU] < HeatHotAt {
		cause = HeatCauseMem
	}
	h.heat.mu.Lock()
	defer h.heat.mu.Unlock()
	if h.heat.workers == nil {
		h.heat.workers = map[string]heatEntry{}
	}
	prev, had := h.heat.workers[workerID]
	score := SmoothHeat(prev.heat.Score, had, raw, now.Sub(prev.at))
	if (full || ramSaturated || coolingDown) && score <= HeatHotAt {
		// Unschedulable (full, RAM saturated, or cooling down after shed): never cooler than heavy.
		score = math.Max(score, HeatHotAt+0.01)
	}
	score = math.Round(clamp01(score)*1000) / 1000
	wh := WorkerHeat{
		Score: score, Raw: math.Round(raw*1000) / 1000, Level: HeatLevel(score), Cause: cause,
		Components: comps, Full: full, UpdatedAt: now.UTC(),
	}
	bucket, finished := prev.bucket.add(now, m, score, cause)
	bucket.spoolSeq = max(bucket.spoolSeq, seq)
	h.heat.workers[workerID] = heatEntry{heat: wh, at: now, bucket: bucket}
	if finished.n > 0 {
		h.heat.pending = append(h.heat.pending, finished.sample(workerID))
	}
	return wh
}

// workerHeat returns a worker's latest heat (nil before its first heartbeat).
func (h *Hub) workerHeat(workerID string) *WorkerHeat {
	h.heat.mu.Lock()
	defer h.heat.mu.Unlock()
	e, ok := h.heat.workers[workerID]
	if !ok {
		return nil
	}
	wh := e.heat
	return &wh
}

// forgetHeat drops a worker's heat (disconnected or removed). Its in-progress history
// bucket still goes out with the next flush (dropped by the store if the machine is gone).
func (h *Hub) forgetHeat(workerID string) {
	h.heat.mu.Lock()
	if e, ok := h.heat.workers[workerID]; ok && e.bucket.n > 0 {
		h.heat.pending = append(h.heat.pending, e.bucket.sample(workerID))
	}
	delete(h.heat.workers, workerID)
	h.heat.mu.Unlock()
}
