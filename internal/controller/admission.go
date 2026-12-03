package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/store"
)

// Admission states (SYR-YQW8V): deterministic two-tier watermark hysteresis separating
// "admit new work", "hold queue while running work finishes", and "shed running work".
const (
	AdmissionAccepting   = "accepting"
	AdmissionPacing      = "pacing"
	AdmissionHolding     = "holding"
	AdmissionCoolingDown = "cooling_down"
	AdmissionFull        = "full"
	AdmissionPaused      = "paused"

	// DefaultPaceWindow is the minimum stagger between consecutive task launches on a
	// machine with active >= 1 (bypassed when >50% of total RAM is free and load is light).
	DefaultPaceWindow = 60 * time.Second

	// HoldLoadThreshold is the smoothed load score above which new automatic admissions
	// are held so running work can finish without triggering OOM sheds.
	HoldLoadThreshold = 0.70

	// provisionalTTL bounds how long a newly dispatched task's provisional reserve is
	// held before the worker's heartbeat reflects the live session RSS.
	provisionalTTL = 20 * time.Second
)

// WorkerAdmission is a machine's deterministic admission state for new work.
type WorkerAdmission struct {
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	NextAdmitAt   *time.Time `json:"next_admit_at,omitzero"`
	CooldownUntil *time.Time `json:"cooldown_until,omitzero"`
	EffectiveMax  int        `json:"effective_max,omitzero"`
	HardCap       int        `json:"hard_cap,omitzero"`
}

type provisionalLaunch struct {
	at     time.Time
	peakMB uint64
}

type admissionTracker struct {
	mu           sync.Mutex
	paceWindow   time.Duration
	lastLaunchAt map[string]time.Time
	provisional  map[string][]provisionalLaunch
}

func (a *admissionTracker) window() time.Duration {
	if a.paceWindow > 0 {
		return a.paceWindow
	}
	return DefaultPaceWindow
}

// recordLaunch notes a task dispatch to workerID so slow-start pacing and provisional
// RAM reservations take effect immediately before the next heartbeat arrives.
func (a *admissionTracker) recordLaunch(workerID string, peakMB uint64, now time.Time) {
	if workerID == "" {
		return
	}
	if peakMB == 0 {
		peakMB = capacity.UnknownTaskPeakMB
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastLaunchAt == nil {
		a.lastLaunchAt = map[string]time.Time{}
	}
	if a.provisional == nil {
		a.provisional = map[string][]provisionalLaunch{}
	}
	a.lastLaunchAt[workerID] = now
	a.provisional[workerID] = append(pruneProvisionals(a.provisional[workerID], now), provisionalLaunch{at: now, peakMB: peakMB})
}

// provisionalReserveMB returns the sum of recent launch reserves not yet reflected in a
// heartbeat (within provisionalTTL).
func (a *admissionTracker) provisionalReserveMB(workerID string, now time.Time) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := pruneProvisionals(a.provisional[workerID], now)
	if len(list) == 0 {
		delete(a.provisional, workerID)
		return 0
	}
	a.provisional[workerID] = list
	var total int
	for _, p := range list {
		total += int(p.peakMB)
	}
	return total
}

func (a *admissionTracker) lastLaunch(workerID string) (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.lastLaunchAt[workerID]
	return t, ok
}

func (a *admissionTracker) forget(workerID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.lastLaunchAt, workerID)
	delete(a.provisional, workerID)
}

func pruneProvisionals(in []provisionalLaunch, now time.Time) []provisionalLaunch {
	if len(in) == 0 {
		return nil
	}
	var out []provisionalLaunch
	for _, p := range in {
		if now.Sub(p.at) < provisionalTTL {
			out = append(out, p)
		}
	}
	return out
}

// evaluateAdmission computes a machine's deterministic AdmissionState given its active
// count, dynamic ceiling, headroom, smoothed heat, and next task's expected peak.
func (a *admissionTracker) evaluate(
	workerID string,
	active, effectiveMax, hardCap int,
	hr *capacity.Headroom,
	heat *WorkerHeat,
	nextReserveMB int,
	now time.Time,
) WorkerAdmission {
	if effectiveMax <= 0 {
		effectiveMax = 1
	}
	if hardCap < effectiveMax {
		hardCap = effectiveMax
	}
	if nextReserveMB <= 0 {
		nextReserveMB = capacity.UnknownTaskPeakMB
	}
	wa := WorkerAdmission{
		State:        AdmissionAccepting,
		EffectiveMax: effectiveMax,
		HardCap:      hardCap,
	}
	if hr != nil && hr.ShedCooldownUntil != nil && now.Before(*hr.ShedCooldownUntil) {
		until := *hr.ShedCooldownUntil
		wa.State = AdmissionCoolingDown
		wa.CooldownUntil = &until
		wa.Reason = fmt.Sprintf("cooling down after memory-pressure shed (%s left)", until.Sub(now).Round(time.Second))
		return wa
	}
	if active >= effectiveMax {
		wa.State = AdmissionFull
		wa.Reason = fmt.Sprintf("at concurrency ceiling (%d/%d)", active, effectiveMax)
		return wa
	}
	if hr != nil && hr.RAMMB < nextReserveMB {
		wa.State = AdmissionHolding
		wa.Reason = fmt.Sprintf("holding: RAM headroom %d MB below launch reserve %d MB", hr.RAMMB, nextReserveMB)
		return wa
	}
	if heat != nil && heat.Score >= HoldLoadThreshold {
		wa.State = AdmissionHolding
		wa.Reason = fmt.Sprintf("holding: machine load %.0f%% in hold band (%s)", heat.Score*100, heat.Cause)
		return wa
	}
	if active >= 1 {
		if last, ok := a.lastLaunch(workerID); ok {
			next := last.Add(a.window())
			if now.Before(next) {
				plentyRAM := hr != nil && hr.TotalRAMMB > 0 && hr.RAMMB > hr.TotalRAMMB/2
				lightLoad := heat == nil || heat.Score < HeatWarmAt
				if !(plentyRAM && lightLoad) {
					wa.State = AdmissionPacing
					wa.NextAdmitAt = &next
					wa.Reason = fmt.Sprintf("pacing launches for warmup (%s left)", next.Sub(now).Round(time.Second))
					return wa
				}
			}
		}
	}
	return wa
}

// workerShare resolves w's live Syre Share & Boost-when-away state.
func (h *Hub) workerShare(w store.Worker) policy.ShareResolution {
	userIdleS := int64(-1)
	if m := h.WorkerMetrics(w.ID); m != nil && m.Load != nil && m.Load.UserIdleS != nil {
		userIdleS = *m.Load.UserIdleS
	}
	return policy.ResolveShare(workerPolicy(w), userIdleS)
}

// workerAdmission computes w's current deterministic admission state.
func (h *Hub) workerAdmission(ctx context.Context, w store.Worker, active, nextReserveMB int) WorkerAdmission {
	share := h.workerShare(w)
	if share.EffectiveSharePct <= 0 {
		return WorkerAdmission{
			State:  AdmissionPaused,
			Reason: "Syre Share is set to 0% (paused)",
		}
	}
	hr := h.workerHeadroom(ctx, w)
	heat := h.workerHeat(w.ID)
	eff, hard := h.workerConcurrencyLimits(w)
	return h.admission.evaluate(w.ID, active, eff, hard, hr, heat, nextReserveMB, time.Now())
}

// workerConcurrencyLimits returns (effectiveMax, hardCap) for w using hardware-derived
// hard_cap (scaled by effective Syre Share and clamped by policy/directives) and the
// AIMD dynamic ceiling (SYR-3BTDC, SYR-6KKCC).
func (h *Hub) workerConcurrencyLimits(w store.Worker) (int, int) {
	facts := decodeWorkerFacts(w.FactsJSON)
	pol := workerPolicy(w)
	hardCap := deriveHardwareHardCap(facts, pol, w.MaxConcurrent)
	// Respect manual throttle directives that lowered w.MaxConcurrent below hardware cap.
	if w.MaxConcurrent > 0 && w.MaxConcurrent < hardCap && pol != nil && pol.MaxSessions > 0 {
		hardCap = min(hardCap, w.MaxConcurrent)
	}
	share := h.workerShare(w)
	hardCap = policy.ScaleHardCap(hardCap, share.EffectiveSharePct)
	if hardCap <= 0 {
		return 0, 0
	}
	eff, hard, _ := h.aimd.limits(w.ID, hardCap)
	return eff, hard
}

