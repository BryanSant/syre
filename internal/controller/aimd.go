package controller

import (
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// DefaultAIMDRecoveryWindow is the duration of clean, healthy operation under demand
// required before AIMD increments a machine's effective_max by 1.
const DefaultAIMDRecoveryWindow = 15 * time.Minute

// MaxDerivedHardCap is the upper sanity bound for hardware-derived hard_cap.
const MaxDerivedHardCap = 12

// deriveHardwareHardCap computes a machine's concurrency hard_cap from its hardware
// facts, manual policy cap, and legacy MaxConcurrent fallback (SYR-3BTDC).
// When facts are absent (e.g. before worker.facts or in unit tests), falls back to
// max(configuredMax, 1). Policy max_sessions clamps downward when set.
func deriveHardwareHardCap(facts *protocol.MachineFacts, pol *protocol.MachinePolicy, configuredMax int) int {
	hardCap := max(configuredMax, 1)
	if facts != nil && (facts.CPUCores > 0 || facts.RAMTotalMB > 0) {
		cpuCap := max(1, facts.CPUCores/2)
		ramCap := max(1, int(facts.RAMTotalMB/4096))
		if facts.CPUCores == 0 {
			cpuCap = ramCap
		}
		if facts.RAMTotalMB == 0 {
			ramCap = cpuCap
		}
		hw := min(cpuCap, ramCap)
		if hw < 1 {
			hw = 1
		}
		if hw > MaxDerivedHardCap {
			hw = MaxDerivedHardCap
		}
		hardCap = hw
	}
	if pol != nil && pol.MaxSessions > 0 && pol.MaxSessions < hardCap {
		hardCap = pol.MaxSessions
	}
	return max(hardCap, 1)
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

func initialEffectiveMax(hardCap int) int {
	if hardCap <= 1 {
		return 1
	}
	init := hardCap / 2
	if init < 2 {
		init = 2
	}
	if init > hardCap {
		init = hardCap
	}
	return init
}

func (a *aimdTracker) ensureLocked(workerID string, hardCap int) *aimdEntry {
	if a.workers == nil {
		a.workers = map[string]*aimdEntry{}
	}
	e, ok := a.workers[workerID]
	if !ok {
		e = &aimdEntry{
			effectiveMax:     initialEffectiveMax(hardCap),
			lastAdjustReason: "initial slow-start ceiling",
		}
		a.workers[workerID] = e
	}
	if hardCap < 1 {
		hardCap = 1
	}
	if e.effectiveMax > hardCap {
		e.effectiveMax = hardCap
	}
	if e.effectiveMax < 1 {
		e.effectiveMax = 1
	}
	return e
}

// limits returns (effectiveMax, hardCap, lastAdjustReason) for workerID.
func (a *aimdTracker) limits(workerID string, hardCap int) (int, int, string) {
	if hardCap < 1 {
		hardCap = 1
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, hardCap)
	return e.effectiveMax, hardCap, e.lastAdjustReason
}

// onShed applies multiplicative backoff on a memory-pressure shed, setting
// effective_max = max(1, activeAtShed-1) (or max(1, current/2) if activeAtShed <= 0)
// and resetting the clean recovery window.
func (a *aimdTracker) onShed(workerID string, activeAtShed, hardCap int, now time.Time) int {
	if hardCap < 1 {
		hardCap = 1
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, hardCap)
	var next int
	if activeAtShed > 0 {
		next = max(1, activeAtShed-1)
	} else {
		next = max(1, e.effectiveMax/2)
	}
	if next > hardCap {
		next = hardCap
	}
	e.effectiveMax = next
	e.cleanSince = time.Time{}
	e.lastAdjustReason = "memory-pressure shed backoff"
	e.lastAdjustAt = now
	return e.effectiveMax
}

// onHeartbeat evaluates demand-gated additive recovery: when active >= effective_max,
// load is healthy (< HoldLoadThreshold), and not cooling down for at least recoveryWindow,
// effective_max increments by 1 up to hardCap.
func (a *aimdTracker) onHeartbeat(workerID string, active, hardCap int, heat *WorkerHeat, coolingDown bool, now time.Time) int {
	if hardCap < 1 {
		hardCap = 1
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.ensureLocked(workerID, hardCap)
	healthy := !coolingDown && (heat == nil || heat.Score < HoldLoadThreshold)
	if !healthy {
		e.cleanSince = time.Time{}
		return e.effectiveMax
	}
	if e.effectiveMax < hardCap && active >= e.effectiveMax {
		if e.cleanSince.IsZero() {
			e.cleanSince = now
		} else if now.Sub(e.cleanSince) >= a.window() {
			e.effectiveMax = min(hardCap, e.effectiveMax+1)
			e.cleanSince = now
			e.lastAdjustReason = "clean window additive recovery"
			e.lastAdjustAt = now
		}
	} else if active < e.effectiveMax {
		e.cleanSince = time.Time{}
	}
	return e.effectiveMax
}

func (a *aimdTracker) forget(workerID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.workers, workerID)
}
