package capacity

import (
	"math"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Machine load (SYR-RJ8P7, SYR-AFM5H): one smoothed 0..1 load score per machine and its
// dominant cause, from the heartbeat metrics and Headroom. The raw score is the maximum
// of its components (each 0..1):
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
// register immediately and cool down smoothly. The hub keeps each machine's smoothed
// score; syred's tray shows its own machine's raw one. Levels: light < 0.4, medium
// 0.4–0.75, heavy > 0.75.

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

// LoadCauses lists every LoadCause in tie-break order.
var LoadCauses = []LoadCause{LoadCauseCPU, LoadCauseMem, LoadCauseGPU, LoadCauseDisk}

// Asymmetric EWMA time constants (SYR-AFM5H): fast attack on rising load, slow release
// on falling load, and instant snap upward at or above LoadSnapAt. Per-session load uses
// a shorter release (SessionLoadTauDown) so a session that finishes heavy work cools back
// to light within a couple of heartbeats instead of lingering hot while idle.
const (
	LoadTauUp          = 4 * time.Second
	LoadTauDown        = 35 * time.Second
	SessionLoadTauDown = 12 * time.Second
	LoadSnapAt         = 0.85
)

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

// Clamp01 is v clamped to 0..1 (NaN is 0).
func Clamp01(v float64) float64 {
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

// MemPressure is the 0..1 memory component for headroomMB of RAM headroom on a machine
// reporting m (total memory and swap).
func MemPressure(headroomMB float64, m *protocol.WorkerMetrics) float64 {
	comfort := comfortableHeadroomMB(m.MemTotalMB)
	var mem float64
	switch {
	case headroomMB <= 0:
		mem = 1
	case headroomMB >= comfort:
		mem = 0
	default:
		mem = math.Pow(Clamp01(1-headroomMB/comfort), memCurve)
	}
	if headroomMB < comfort {
		// Swapping under tight headroom: push toward heavy by the share of swap in use.
		mem += swapShare(m) * memSwapWeight
	}
	return Clamp01(mem)
}

func swapShare(m *protocol.WorkerMetrics) float64 {
	if m.SwapTotalMB == 0 || m.SwapUsedMB == 0 {
		return 0
	}
	return float64(m.SwapUsedMB) / float64(m.SwapTotalMB)
}

// MemHoldHeadroomMB is the RAM headroom at or below which MemPressure reaches score on a
// machine reporting m: MemPressure's inverse, so the hub's meters' memory limit is the
// hold band's own line.
func MemHoldHeadroomMB(score float64, m *protocol.WorkerMetrics) float64 {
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

// LoadComponents computes the 0..1 resource components of one sample, using the hub's
// Headroom hr when there is one (nil: from the raw metrics alone, as syred's tray and
// spool replay do).
func LoadComponents(m *protocol.WorkerMetrics, hr *Headroom) map[LoadCause]float64 {
	c := map[LoadCause]float64{}
	if m != nil {
		c[LoadCauseCPU] = Clamp01(m.CPUPercent / 100)
		if m.MemTotalMB > 0 {
			var headroomMB float64
			if hr != nil {
				headroomMB = float64(hr.RAMMB)
			} else {
				headroomMB = float64(m.MemTotalMB) - float64(m.MemUsedMB)
			}
			c[LoadCauseMem] = MemPressure(headroomMB, m)
		}
		if m.GPUPercent != nil {
			c[LoadCauseGPU] = Clamp01(*m.GPUPercent / 100)
		}
	}
	// Disk is a floor, not a gradient: free space is not load, so it counts only when the
	// root volume is below the survival reserve, the same line the admission gate holds at
	// (Headroom.DiskFits).
	switch {
	case hr != nil && hr.DiskHeadroomGB != nil:
		if !hr.DiskFits() {
			c[LoadCauseDisk] = 1
		}
	case m != nil && m.DiskTotalGB > 0 && int(m.DiskFreeGB) < DiskSurvivalReserveGB:
		c[LoadCauseDisk] = 1
	}
	return c
}

// RawLoad is the unsmoothed score of components, their maximum, and its dominant cause
// (ties: cpu, mem, gpu, disk).
func RawLoad(c map[LoadCause]float64) (float64, LoadCause) {
	best, cause := -1.0, LoadCauseCPU
	for _, k := range LoadCauses {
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
	return smoothLoadWith(prev, hasPrev, raw, dt, LoadTauUp, LoadTauDown)
}

// SmoothSessionLoad folds a session's raw load into its previous smoothed score using
// fast attack (LoadTauUp, snap at >= LoadSnapAt) and brisk release (SessionLoadTauDown).
func SmoothSessionLoad(prev float64, hasPrev bool, raw float64, dt time.Duration) float64 {
	return smoothLoadWith(prev, hasPrev, raw, dt, LoadTauUp, SessionLoadTauDown)
}

func smoothLoadWith(prev float64, hasPrev bool, raw float64, dt, tauUp, tauDown time.Duration) float64 {
	if !hasPrev || dt <= 0 {
		if hasPrev {
			return prev
		}
		return raw
	}
	if raw > prev && raw >= LoadSnapAt {
		return raw
	}
	tau := tauDown
	if raw > prev {
		tau = tauUp
	}
	alpha := 1 - math.Exp(-dt.Seconds()/tau.Seconds())
	return prev + alpha*(raw-prev)
}

// SessionRawLoad computes a session's unsmoothed 0..1 share of its machine's CPU and
// memory capacity (max of cpu_percent/(cores*100) and rss_mb/mem_total_mb) and the
// dominant cause (ties break to cpu). Unknown capacity (<= 0) leaves that component 0.
func SessionRawLoad(cpuPercent float64, rssMB uint64, cpuCores int, memTotalMB uint64) (float64, protocol.SessionLoadCause) {
	var cpu, mem float64
	if cpuCores > 0 && cpuPercent > 0 {
		cpu = Clamp01(cpuPercent / (float64(cpuCores) * 100))
	}
	if memTotalMB > 0 && rssMB > 0 {
		mem = Clamp01(float64(rssMB) / float64(memTotalMB))
	}
	if mem > cpu {
		return mem, protocol.SessionLoadCauseMem
	}
	return cpu, protocol.SessionLoadCauseCPU
}
