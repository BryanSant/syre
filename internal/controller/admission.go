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

	// waiting is, per machine, what the queued work the last scheduling pass left waiting
	// on that machine's admission needs. A heartbeat that opens the machine's admission
	// runs the scheduler again (onWorkerHeartbeat).
	waiting map[string]admissionWait
	// rearm runs the scheduler when the earliest time-based gate (pace window, shed
	// cooldown) among the last pass's refusals opens, so queued work never waits for an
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

// admissionWait is a machine whose admission refused a queued task in a scheduling pass.
type admissionWait struct {
	workerID  string
	reserveMB int // the smallest launch reserve waiting
	throttle  int // the machine.throttle limit the pass applied (0: none)
	// opensAt is when a time-based gate opens (pace window, shed cooldown); zero when the
	// refusal ends on a measurement (headroom, load) or a running task ending.
	opensAt time.Time
}

func admissionWaitOf(workerID string, adm WorkerAdmission, reserveMB, throttle int) admissionWait {
	w := admissionWait{workerID: workerID, reserveMB: reserveMB, throttle: throttle}
	switch {
	case adm.NextAdmitAt != nil:
		w.opensAt = *adm.NextAdmitAt
	case adm.CooldownUntil != nil:
		w.opensAt = *adm.CooldownUntil
	}
	return w
}

// setWaiting replaces what the scheduler waits on with waits (the last pass's refusals
// of work it left queued) and arms kick for the earliest time-based gate among them.
func (a *admissionTracker) setWaiting(waits []admissionWait, kick func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.waiting = nil
	var earliest time.Time
	for _, w := range waits {
		if a.waiting == nil {
			a.waiting = map[string]admissionWait{}
		}
		if cur, ok := a.waiting[w.workerID]; !ok || w.reserveMB < cur.reserveMB {
			a.waiting[w.workerID] = w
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

// waitingOn is what the queued work waiting on workerID's admission needs; ok is false
// when none waits there.
func (a *admissionTracker) waitingOn(workerID string) (admissionWait, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.waiting[workerID]
	return w, ok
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
	if load != nil && load.Score >= HoldLoadThreshold {
		wa.State = AdmissionHolding
		wa.Reason = fmt.Sprintf("holding: machine load %.0f%% in hold band (%s)", load.Score*100, load.Cause)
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
				lightLoad := load == nil || load.Score < LoadMediumAt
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

// throttled bounds a's ceiling by a machine.throttle directive's limit: a machine with
// active sessions at the limit is full.
func (a WorkerAdmission) throttled(limit, active int) WorkerAdmission {
	a.EffectiveMax = min(a.EffectiveMax, limit)
	a.HardCap = min(a.HardCap, limit)
	if a.State == AdmissionAccepting && active >= limit {
		a.State = AdmissionFull
		a.Reason = fmt.Sprintf("at the throttle directive's limit (%d/%d)", active, limit)
	}
	return a
}

// rescheduleIfAdmitted runs the scheduler when w's admission, which held queued work in
// the last pass, now accepts it: a heartbeat measured room for it, its load eased, or
// AIMD raised its ceiling.
func (h *Hub) rescheduleIfAdmitted(ctx context.Context, w store.Worker) {
	wait, ok := h.admission.waitingOn(w.ID)
	if !ok {
		return
	}
	active := h.ActiveTaskCounts()[w.ID]
	adm := h.workerAdmission(ctx, w, active, wait.reserveMB)
	if wait.throttle > 0 {
		adm = adm.throttled(wait.throttle, active)
	}
	if adm.State == AdmissionAccepting {
		h.kickScheduler()
	}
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
	load := h.workerLoad(w.ID)
	eff, hard := h.workerConcurrencyLimits(w)
	return h.admission.evaluate(w.ID, active, eff, hard, hr, load, nextReserveMB, time.Now())
}

// workerConcurrencyLimits returns (effectiveMax, hardCap) for w using hardware-derived
// hard_cap (scaled by effective Syre Share and clamped by policy/directives) and the
// AIMD dynamic ceiling (SYR-3BTDC, SYR-6KKCC).
func (h *Hub) workerConcurrencyLimits(w store.Worker) (int, int) {
	facts := decodeWorkerFacts(w.FactsJSON)
	pol := workerPolicy(w)
	hardCap := deriveHardwareHardCap(facts, pol)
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
