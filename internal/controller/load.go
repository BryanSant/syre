package controller

import (
	"math"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A machine's load (capacity.LoadComponents, capacity.SmoothLoad): the hub smooths each
// machine's raw score, and a machine whose RAM or disk headroom is exhausted or that is
// in shed cooldown is never shown cooler than heavy.

type loadEntry struct {
	load fleetapi.WorkerLoad
	// demand is the smoothed score without the heavy floor (WorkerLoad.demand).
	demand float64
	at     time.Time
	// bucket accumulates the current 15-second history bucket (see load_history.go).
	bucket vitalsBucket
}

// sessionLoadEntry is one session's smoothed score (unrounded: a score rounded for the
// wire and fed back would stop decaying at 0.001) and the time of the sample it is from,
// by the machine's clock.
type sessionLoadEntry struct {
	score float64
	at    time.Time
}

type loadState struct {
	mu      sync.Mutex
	workers map[string]loadEntry
	// sessions holds each worker's per-session EWMA state (workerID → session key → entry),
	// pruned on every heartbeat to the sessions present in that worker's latest sample.
	sessions map[string]map[string]sessionLoadEntry
	// pending holds finished history buckets until the next flush (load_history.go).
	pending []store.VitalsSample
}

// updateLoad folds a heartbeat into a worker's load without headroom context.
func (h *Hub) updateLoad(workerID string, m *protocol.WorkerMetrics, full bool, now time.Time, spoolSeq ...uint64) fleetapi.WorkerLoad {
	return h.updateLoadWithHeadroom(workerID, m, nil, full, now, spoolSeq...)
}

// updateLoadWithHeadroom folds a heartbeat and its computed capacity.Headroom into a
// worker's load and returns it. The heartbeat's vitals and smoothed score are also folded
// into the worker's current history bucket; a finished bucket waits in pending for flush.
func (h *Hub) updateLoadWithHeadroom(workerID string, m *protocol.WorkerMetrics, hr *capacity.Headroom, full bool, now time.Time, spoolSeq ...uint64) fleetapi.WorkerLoad {
	var seq uint64
	if len(spoolSeq) > 0 {
		seq = spoolSeq[0]
	}
	comps := capacity.LoadComponents(m, hr)
	raw, cause := capacity.RawLoad(comps)
	ramSaturated := (hr != nil && hr.RAMMB < capacity.SmallClassPeakMB) || comps[capacity.LoadCauseMem] >= 0.90
	diskSaturated := (hr != nil && !hr.DiskFits()) || comps[capacity.LoadCauseDisk] >= 1
	coolingDown := hr != nil && hr.ShedCooldownUntil != nil && now.Before(*hr.ShedCooldownUntil)
	if coolingDown && cause == capacity.LoadCauseCPU && comps[capacity.LoadCauseCPU] < capacity.LoadHeavyAt {
		cause = capacity.LoadCauseMem
	}
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	if h.load.workers == nil {
		h.load.workers = map[string]loadEntry{}
	}
	prev, had := h.load.workers[workerID]
	score := capacity.SmoothLoad(prev.load.Score, had, raw, now.Sub(prev.at))
	demand := math.Round(capacity.Clamp01(capacity.SmoothLoad(prev.demand, had, raw, now.Sub(prev.at)))*1000) / 1000
	if (ramSaturated || diskSaturated || coolingDown) && score <= capacity.LoadHeavyAt {
		// Unschedulable due to resource exhaustion or shed cooldown: never cooler than heavy.
		score = math.Max(score, capacity.LoadHeavyAt+0.01)
	}
	score = math.Round(capacity.Clamp01(score)*1000) / 1000
	wh := fleetapi.WorkerLoad{
		Score: score, Raw: math.Round(raw*1000) / 1000, Level: capacity.LoadLevelOf(score), Cause: cause,
		Components: comps, Full: full, UpdatedAt: now.UTC(), Demand: demand, DemandKnown: true,
	}
	bucket, finished := prev.bucket.add(now, m, score, cause)
	bucket.spoolSeq = max(bucket.spoolSeq, seq)
	h.load.workers[workerID] = loadEntry{load: wh, demand: demand, at: now, bucket: bucket}
	if finished.n > 0 {
		h.load.pending = append(h.load.pending, finished.sample(workerID))
	}
	return wh
}

// fleetLoadMachine is what one online machine contributes to the fleet's load.
type fleetLoadMachine struct {
	load *fleetapi.WorkerLoad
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
func fleetLoad(machines []fleetLoadMachine, blocked bool) *fleetapi.FleetLoad {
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
	causeWeight := map[capacity.LoadCause]float64{}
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
	if blocked && score <= capacity.LoadHeavyAt {
		score = capacity.LoadHeavyAt + 0.01
	}
	score = math.Round(capacity.Clamp01(score)*1000) / 1000
	var cause capacity.LoadCause
	best := -1.0
	for _, c := range capacity.LoadCauses {
		if cw, ok := causeWeight[c]; ok && cw > best {
			cause, best = c, cw
		}
	}
	return &fleetapi.FleetLoad{Score: score, Level: capacity.LoadLevelOf(score), Cause: cause}
}

// fleetLoadOf is fleetLoad over the fleet's status views and the count of each admission
// state among its online machines.
func fleetLoadOf(views []fleetapi.WorkerStatusView, states map[fleetapi.AdmissionState]int, onlineCount int) *fleetapi.FleetLoad {
	machines := make([]fleetLoadMachine, 0, len(views))
	for _, v := range views {
		if v.Status != store.WorkerOnline {
			continue
		}
		m := fleetLoadMachine{load: v.Load, paused: v.Drained || (v.Admission != nil && v.Admission.State == fleetapi.AdmissionPaused)}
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
	blocked := onlineCount > 0 && states[fleetapi.AdmissionAccepting] == 0 && states[fleetapi.AdmissionPaused] < onlineCount
	return fleetLoad(machines, blocked)
}

// workerLoad returns a worker's latest load (nil before its first heartbeat).
func (h *Hub) workerLoad(workerID string) *fleetapi.WorkerLoad {
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	e, ok := h.load.workers[workerID]
	if !ok {
		return nil
	}
	wh := e.load
	return &wh
}

// sessionLoadKey identifies one SessionLoad entry within a worker's EWMA table.
func sessionLoadKey(s protocol.SessionLoad) string {
	switch {
	case s.TaskID != "":
		return "task:" + s.TaskID
	case s.ChatID != "":
		return "chat:" + s.ChatID
	case s.ExternalID != "":
		return "observed:" + s.ExternalID
	default:
		return ""
	}
}

// machineSize is what a session's load is a share of: the machine's logical cores and
// memory, from its hello and each later facts report (0: unknown).
type machineSize struct {
	cpuCores   int
	ramTotalMB uint64
}

func machineSizeOf(f *protocol.MachineFacts) *machineSize {
	if f == nil {
		return &machineSize{}
	}
	return &machineSize{cpuCores: f.CPUCores, ramTotalMB: f.RAMTotalMB}
}

// machineSize is the connection's machine size (zero before its facts are known).
func (wc *workerConn) machineSize() machineSize {
	if s := wc.size.Load(); s != nil {
		return *s
	}
	return machineSize{}
}

// scoreSessionLoads sets Score and Cause on each session of a heartbeat's metrics, in
// place: m is the heartbeat's own, so it is scored before anything else can read it (a
// reader of the hub's metrics never sees a session without its score). A heartbeat
// without sessions drops the machine's smoothing state.
func (h *Hub) scoreSessionLoads(workerID string, size machineSize, m *protocol.WorkerMetrics, now time.Time) {
	if m == nil {
		return
	}
	var sessions []protocol.SessionLoad
	sampleAt := now
	if m.Load != nil {
		sessions = m.Load.Sessions
		if !m.Load.At.IsZero() {
			sampleAt = m.Load.At
		}
	}
	memTotalMB := m.MemTotalMB
	if memTotalMB == 0 {
		memTotalMB = size.ramTotalMB
	}
	h.load.mu.Lock()
	defer h.load.mu.Unlock()
	if len(sessions) == 0 {
		delete(h.load.sessions, workerID)
		return
	}
	if h.load.sessions == nil {
		h.load.sessions = map[string]map[string]sessionLoadEntry{}
	}
	prevMap := h.load.sessions[workerID]
	nextMap := make(map[string]sessionLoadEntry, len(sessions))
	for i := range sessions {
		s := &sessions[i]
		raw, cause := capacity.SessionRawLoad(s.CPUPercent, s.RSSMB, size.cpuCores, memTotalMB)
		key := sessionLoadKey(*s)
		prev, had := prevMap[key]
		dt := sampleAt.Sub(prev.at)
		if had && dt < 0 {
			// The sample is older than the last one: the machine's clock was set back.
			// Start over from this sample (holding the old score until the clock caught
			// up would freeze it for as long as the step was).
			had = false
		}
		entry := sessionLoadEntry{score: capacity.Clamp01(capacity.SmoothSessionLoad(prev.score, had, raw, dt)), at: sampleAt}
		if key != "" {
			nextMap[key] = entry
		}
		s.Score = math.Round(entry.score*1000) / 1000
		s.Cause = cause
	}
	h.load.sessions[workerID] = nextMap
}

// forgetLoad drops a worker's load (disconnected or removed). Its in-progress history
// bucket still goes out with the next flush (dropped by the store if the machine is gone).
func (h *Hub) forgetLoad(workerID string) {
	h.load.mu.Lock()
	if e, ok := h.load.workers[workerID]; ok && e.bucket.n > 0 {
		h.load.pending = append(h.load.pending, e.bucket.sample(workerID))
	}
	delete(h.load.workers, workerID)
	delete(h.load.sessions, workerID)
	h.load.mu.Unlock()
}
