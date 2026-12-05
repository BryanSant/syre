package controller

import (
	"context"
	"fmt"
	"slices"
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

	// waiting is, per machine, the work the last scheduling pass left waiting on that
	// machine's gate. A heartbeat after which the gate would take some of it runs the
	// scheduler again (rescheduleIfAdmitted).
	waiting map[string][]placementWait
	// rearm runs the scheduler when the earliest time-based gate (pace window, shed
	// cooldown) among the last pass's refusals opens, so waiting work never waits for an
	// unrelated event. One firing after Shutdown does nothing (goBackground refuses).
	rearm *time.Timer
}

func (a *admissionTracker) window() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paceWindow > 0 {
		return a.paceWindow
	}
	return DefaultPaceWindow
}

// setWaiting replaces what the scheduler waits on with waits (the last pass's refusals
// of work it left waiting) and arms kick for the earliest time-based gate among them.
func (a *admissionTracker) setWaiting(waits []placementWait, kick func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.waiting = nil
	var earliest time.Time
	for _, w := range waits {
		if a.waiting == nil {
			a.waiting = map[string][]placementWait{}
		}
		if !slices.ContainsFunc(a.waiting[w.workerID], func(o placementWait) bool { return o.ask == w.ask }) {
			a.waiting[w.workerID] = append(a.waiting[w.workerID], w)
		}
		if !w.opensAt.IsZero() && (earliest.IsZero() || w.opensAt.Before(earliest)) {
			earliest = w.opensAt
		}
	}
	if a.rearm != nil {
		a.rearm.Stop()
		a.rearm = nil
	}
	if !earliest.IsZero() {
		a.rearm = time.AfterFunc(max(time.Until(earliest), 0), kick)
	}
}

// waitingOn is the work waiting on workerID's gate.
func (a *admissionTracker) waitingOn(workerID string) []placementWait {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.waiting[workerID])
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
	delete(a.waiting, workerID)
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
// count, dynamic ceiling, headroom, smoothed load, and next task's expected peak.
func (a *admissionTracker) evaluate(
	workerID string,
	active, effectiveMax, hardCap int,
	hr *capacity.Headroom,
	load *WorkerLoad,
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
		return wa.coolingDown(*hr.ShedCooldownUntil, now)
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
	if load != nil && load.holdScore() >= HoldLoadThreshold {
		wa.State = AdmissionHolding
		wa.Reason = fmt.Sprintf("holding: machine load %.0f%% in hold band (%s)", load.holdScore()*100, load.Cause)
		return wa
	}
	if active >= 1 {
		if last, ok := a.lastLaunch(workerID); ok {
			next := last.Add(a.window())
			if now.Before(next) {
				// Only measured headroom bypasses the pace (SYR-YQW8V): a machine whose
				// headroom is not known yet (its first heartbeat has not arrived) is
				// paced, and that heartbeat runs the scheduler again.
				plentyRAM := hr != nil && hr.TotalRAMMB > 0 && hr.RAMMB > hr.TotalRAMMB/2
				lightLoad := load == nil || load.holdScore() < LoadMediumAt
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

// coolingDown is a's state while the machine cools down after a memory-pressure shed.
func (a WorkerAdmission) coolingDown(until, now time.Time) WorkerAdmission {
	a.State = AdmissionCoolingDown
	a.CooldownUntil = &until
	a.Reason = fmt.Sprintf("cooling down after memory-pressure shed (%s left)", until.Sub(now).Round(time.Second))
	return a
}

// workerAdmission computes w's deterministic admission state for automatic work with
// active slots in use, under the slot limit limit (extra of it from slot overrides).
func (h *Hub) workerAdmission(ctx context.Context, w store.Worker, active, nextReserveMB, limit, extra int) WorkerAdmission {
	share := h.workerShare(w)
	if share.EffectiveSharePct <= 0 {
		return WorkerAdmission{
			State:  AdmissionPaused,
			Reason: "Syre Share is set to 0% (paused)",
		}
	}
	now := time.Now()
	hr := h.workerHeadroom(ctx, w)
	eff, hard := h.workerConcurrencyLimits(w, limit, extra)
	if hr == nil {
		// No headroom measured yet: the shed cooldown still holds.
		if until, ok := h.shedCooldown.until(w.ID); ok {
			return WorkerAdmission{EffectiveMax: eff, HardCap: hard}.coolingDown(until, now)
		}
	}
	return h.admission.evaluate(w.ID, active, eff, hard, hr, h.workerLoad(w.ID), nextReserveMB, now)
}

// aimdHardCap is the AIMD hard cap of w (SYR-3BTDC, SYR-6KKCC): derived from its
// hardware (base, its configured slot limit, when it reported no facts) and scaled by
// its effective Syre Share; 0 when Share pauses it.
func (h *Hub) aimdHardCap(w store.Worker, base int) int {
	hardCap := deriveHardwareHardCap(decodeWorkerFacts(w.FactsJSON), workerPolicy(w))
	if hardCap <= 0 {
		hardCap = max(base, 1)
	}
	return policy.ScaleHardCap(hardCap, h.workerShare(w).EffectiveSharePct)
}

// workerConcurrencyLimits returns (effectiveMax, hardCap) for automatic work on w: the
// AIMD ceiling and hard cap, plus the slots overrides add (extra), never above the
// machine's slot limit (limit: configured, overrides, max_sessions, throttle).
func (h *Hub) workerConcurrencyLimits(w store.Worker, limit, extra int) (int, int) {
	hardCap := h.aimdHardCap(w, limit-extra)
	if hardCap <= 0 {
		return 0, 0
	}
	eff, hard, _ := h.aimd.limits(w.ID, hardCap)
	return min(eff+extra, limit), min(hard+extra, limit)
}
