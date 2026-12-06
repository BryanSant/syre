package controller

import (
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/protocol"
)

// DefaultAIMDRecoveryWindow is the duration of clean, healthy operation under demand
// required before AIMD increments a machine's discovered concurrency ceiling by 1.
const DefaultAIMDRecoveryWindow = 15 * time.Minute

// initialSlowStartCeiling computes a machine's conservative initial concurrency probe
// from its hardware facts. There is no hardcoded upper cap: AIMD discovers the true
// ceiling upward while real resources (RAM, CPU/load, disk) remain healthy, unless the
// user explicitly sets a cap via machine policy max_sessions or machine.throttle.
func initialSlowStartCeiling(facts *protocol.MachineFacts, explicitCap int) int {
	seed := 2
	if facts != nil && (facts.CPUCores > 0 || facts.RAMTotalMB > 0) {
		cpuEst := max(1, facts.CPUCores/2)
		ramEst := max(1, int(facts.RAMTotalMB/4096))
		if facts.CPUCores == 0 {
			cpuEst = ramEst
		}
		if facts.RAMTotalMB == 0 {
			ramEst = cpuEst
		}
		base := max(min(cpuEst, ramEst), 1)
		if base <= 1 {
			seed = 1
		} else {
			seed = max(2, base/2)
		}
	}
	if explicitCap > 0 && seed > explicitCap {
		seed = explicitCap
	}
	return max(seed, 1)
}

type aimdEntry struct {
	effectiveMax     int
	cleanSince       time.Time
	lastAdjustReason string
	lastAdjustAt     time.Time
}

type aimdTracker struct {
	mu             sync.Mutex
	recoveryWindow time.Duration
	workers        map[string]*aimdEntry
}

func (a *aimdTracker) window() time.Duration {
	if a.recoveryWindow > 0 {
		return a.recoveryWindow
	}
	return DefaultAIMDRecoveryWindow
}

func (a *aimdTracker) ensureLocked(workerID string, facts *protocol.MachineFacts) *aimdEntry {
	if a.workers == nil {
		a.workers = map[string]*aimdEntry{}
	}
	e, ok := a.workers[workerID]
	if !ok {
		e = &aimdEntry{
			effectiveMax:     initialSlowStartCeiling(facts, 0),
			lastAdjustReason: "initial slow-start ceiling",
		}
		a.workers[workerID] = e
	}
	if e.effectiveMax < 1 {
		e.effectiveMax = 1
	}
	return e
}

func clampExplicitCap(v, explicitCap int) int {
	if explicitCap > 0 && v > explicitCap {
		return explicitCap
	}
	return max(v, 1)
}

// ceiling returns (effectiveMax, lastAdjustReason) for workerID. explicitCap <= 0 means
// no user-configured upper cap; AIMD discovers the ceiling dynamically. Temporary caps
// clamp the returned value without permanently lowering the discovered ceiling.
func (a *aimdTracker) ceiling(workerID string, facts *protocol.MachineFacts, explicitCap int) (int, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, facts)
	return clampExplicitCap(e.effectiveMax, explicitCap), e.lastAdjustReason
}

// onShed applies multiplicative backoff on a memory-pressure shed, setting
// effective_max = max(1, activeAtShed-1) (or max(1, current/2) if activeAtShed <= 0)
// and resetting the clean recovery window.
func (a *aimdTracker) onShed(workerID string, activeAtShed int, facts *protocol.MachineFacts, explicitCap int, now time.Time) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, facts)
	var next int
	if activeAtShed > 0 {
		next = max(1, activeAtShed-1)
	} else {
		next = max(1, e.effectiveMax/2)
	}
	e.effectiveMax = next
	e.cleanSince = time.Time{}
	e.lastAdjustReason = "memory-pressure shed backoff"
	e.lastAdjustAt = now
	return clampExplicitCap(e.effectiveMax, explicitCap)
}

// onHeartbeat evaluates demand-gated additive discovery: when active >= effective_max,
// load is healthy (< HoldLoadThreshold), RAM and disk headroom are healthy, and not
// cooling down for at least recoveryWindow, effective_max increments by 1 (unbounded
// unless explicitCap > 0).
func (a *aimdTracker) onHeartbeat(workerID string, active int, facts *protocol.MachineFacts, explicitCap int, hr *capacity.Headroom, load *WorkerLoad, coolingDown bool, now time.Time) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, facts)
	headroomHealthy := hr == nil || (hr.RAMMB >= capacity.UnknownTaskPeakMB && hr.DiskFits())
	healthy := !coolingDown && headroomHealthy && (load == nil || load.holdScore() < HoldLoadThreshold)
	if !healthy {
		e.cleanSince = time.Time{}
		return clampExplicitCap(e.effectiveMax, explicitCap)
	}
	canGrow := explicitCap <= 0 || e.effectiveMax < explicitCap
	if canGrow && active >= e.effectiveMax {
		if e.cleanSince.IsZero() {
			e.cleanSince = now
		} else if now.Sub(e.cleanSince) >= a.window() {
			e.effectiveMax++
			e.cleanSince = now
			e.lastAdjustReason = "clean window additive recovery"
			e.lastAdjustAt = now
		}
	} else if active < e.effectiveMax {
		e.cleanSince = time.Time{}
	}
	return clampExplicitCap(e.effectiveMax, explicitCap)
}

func (a *aimdTracker) forget(workerID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.workers, workerID)
}
