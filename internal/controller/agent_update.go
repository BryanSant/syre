package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// MsgAgentUpdateStatus (hub -> browser) carries AgentUpdateFleetStatus when it changes.
const MsgAgentUpdateStatus = "agent_update.status"

// FleetAgentUpdateState is the hub's tracked update state for one (worker, agent) pair.
type FleetAgentUpdateState string

const (
	FleetAgentUpdateIdle        FleetAgentUpdateState = "idle"
	FleetAgentUpdateWaiting     FleetAgentUpdateState = "waiting"
	FleetAgentUpdateUpdating    FleetAgentUpdateState = "updating"
	FleetAgentUpdateUpdated     FleetAgentUpdateState = "updated"
	FleetAgentUpdateUpToDate    FleetAgentUpdateState = "up_to_date"
	FleetAgentUpdateFailed      FleetAgentUpdateState = "failed"
	FleetAgentUpdateUnsupported FleetAgentUpdateState = "unsupported"
)

// Agent update settings (settings table).
const (
	agentUpdateEnabledSetting  = "agent_update.enabled"
	agentUpdateIntervalSetting = "agent_update.interval_hours"
	agentUpdateDrainSetting    = "agent_update.drain_minutes"
)

const (
	defaultAgentUpdateIntervalHours = 6
	maxAgentUpdateIntervalHours     = 168
	defaultAgentUpdateDrainMinutes  = 30
	maxAgentUpdateDrainMinutes      = 1440
	agentUpdateFirstCheck           = 2 * time.Minute
	agentUpdateTick                 = 5 * time.Second
	agentUpdateRunTimeout           = 6 * time.Minute
)

// AgentUpdateSettings are the user-configurable fleet agent CLI auto-update settings.
type AgentUpdateSettings struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"`
	DrainMinutes  int  `json:"drain_minutes"`
}

// AgentUpdateEntry is the status of one (worker, agent) pair.
type AgentUpdateEntry struct {
	WorkerID   string                `json:"worker_id"`
	WorkerName string                `json:"worker_name"`
	Agent      string                `json:"agent"`
	Version    string                `json:"version,omitempty"`
	State      FleetAgentUpdateState `json:"state"`
	Method     string                `json:"method,omitempty"`
	Detail     string                `json:"detail,omitempty"`
	Busy       int                   `json:"busy"`
	UpdatedAt  *time.Time            `json:"updated_at,omitempty"`
}

// AgentUpdateFleetStatus is GET /api/agent-updates and MsgAgentUpdateStatus.
type AgentUpdateFleetStatus struct {
	Entries  []AgentUpdateEntry  `json:"entries"`
	Settings AgentUpdateSettings `json:"settings"`
}

type workerAgentKey struct {
	workerID string
	agent    string
}

type agentUpdateRecord struct {
	state      FleetAgentUpdateState
	method     string
	detail     string
	oldVersion string
	newVersion string
	since      time.Time
	updatedAt  *time.Time
	forced     bool
}

// agentUpdateMgr schedules non-disruptive per-(worker, agent) coding-agent CLI upgrades
// across the fleet. While a (worker, agent) is waiting or updating, new dispatches for
// that agent avoid that worker while other agents on the same worker continue normally.
type agentUpdateMgr struct {
	h *Hub

	mu      sync.Mutex
	entries map[workerAgentKey]*agentUpdateRecord
	now     func() time.Time
	kick    chan struct{}
}

func newAgentUpdateMgr(h *Hub) *agentUpdateMgr {
	return &agentUpdateMgr{
		h:       h,
		entries: map[workerAgentKey]*agentUpdateRecord{},
		now:     time.Now,
		kick:    make(chan struct{}, 1),
	}
}

func (m *agentUpdateMgr) settings(ctx context.Context) AgentUpdateSettings {
	saved, _ := m.h.store.GetAllSettings(ctx)
	st := AgentUpdateSettings{
		Enabled:       true,
		IntervalHours: defaultAgentUpdateIntervalHours,
		DrainMinutes:  defaultAgentUpdateDrainMinutes,
	}
	if saved[agentUpdateEnabledSetting] == "false" {
		st.Enabled = false
	}
	if n, err := strconv.Atoi(saved[agentUpdateIntervalSetting]); err == nil && n >= 1 && n <= maxAgentUpdateIntervalHours {
		st.IntervalHours = n
	}
	if n, err := strconv.Atoi(saved[agentUpdateDrainSetting]); err == nil && n >= 0 && n <= maxAgentUpdateDrainMinutes {
		st.DrainMinutes = n
	}
	return st
}

func (m *agentUpdateMgr) setSettings(ctx context.Context, st AgentUpdateSettings) error {
	if st.IntervalHours < 1 || st.IntervalHours > maxAgentUpdateIntervalHours {
		return errBadParam("interval_hours must be between 1 and 168")
	}
	if st.DrainMinutes < 0 || st.DrainMinutes > maxAgentUpdateDrainMinutes {
		return errBadParam("drain_minutes must be between 0 and 1440")
	}
	return m.h.store.SetSettings(ctx, map[string]string{
		agentUpdateEnabledSetting:  strconv.FormatBool(st.Enabled),
		agentUpdateIntervalSetting: strconv.Itoa(st.IntervalHours),
		agentUpdateDrainSetting:    strconv.Itoa(st.DrainMinutes),
	})
}

type errBadParam string

func (e errBadParam) Error() string { return string(e) }

// closed reports whether (workerID, agent) should not accept new work because an upgrade
// is waiting to run or currently running for that agent on that worker.
func (m *agentUpdateMgr) closed(workerID, agent string) bool {
	if m == nil || workerID == "" || agent == "" {
		return false
	}
	key := workerAgentKey{workerID: workerID, agent: strings.ToLower(strings.TrimSpace(agent))}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.entries[key]
	if rec == nil {
		return false
	}
	switch rec.state {
	case FleetAgentUpdateWaiting, FleetAgentUpdateUpdating:
		return true
	case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
		FleetAgentUpdateFailed, FleetAgentUpdateUnsupported:
		return false
	}
	return false
}

// acceptsNewAgentWork reports whether new work for agent may be placed on workerID.
func (h *Hub) acceptsNewAgentWork(workerID, agent string) bool {
	if !h.acceptsNewWork(workerID) {
		return false
	}
	if h.agentUpdates != nil && h.agentUpdates.closed(workerID, agent) {
		return false
	}
	return true
}

func (m *agentUpdateMgr) loop(ctx context.Context) {
	first := time.NewTimer(agentUpdateFirstCheck)
	defer first.Stop()
	tick := time.NewTicker(agentUpdateTick)
	defer tick.Stop()
	var next <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			st := m.settings(ctx)
			if st.Enabled {
				m.enqueueFleet(ctx, "", "", false)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-next:
			st := m.settings(ctx)
			if st.Enabled {
				m.enqueueFleet(ctx, "", "", false)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-m.kick:
			m.advance(ctx)
		case <-tick.C:
			m.advance(ctx)
		}
	}
}

// enqueueFleet queues connected (worker, agent) pairs for a CLI update check.
func (m *agentUpdateMgr) enqueueFleet(ctx context.Context, filterWorker, filterAgent string, force bool) int {
	workers, err := m.h.store.ListWorkers(ctx)
	if err != nil {
		return 0
	}
	filterWorker = strings.TrimSpace(filterWorker)
	filterAgent = strings.ToLower(strings.TrimSpace(filterAgent))
	now := m.now().UTC()
	queued := 0

	m.mu.Lock()
	for _, w := range workers {
		if !m.h.IsWorkerConnected(w.ID) {
			continue
		}
		if filterWorker != "" && w.ID != filterWorker && w.Name != filterWorker && w.SID != filterWorker {
			continue
		}
		for _, a := range w.Agents {
			agent := strings.ToLower(strings.TrimSpace(a))
			if agent == "" || agent == "mock" || agent == "shell" {
				continue
			}
			if filterAgent != "" && agent != filterAgent {
				continue
			}
			key := workerAgentKey{workerID: w.ID, agent: agent}
			rec := m.entries[key]
			if rec != nil && rec.state == FleetAgentUpdateUpdating {
				continue
			}
			if rec == nil {
				rec = &agentUpdateRecord{}
				m.entries[key] = rec
			}
			rec.state = FleetAgentUpdateWaiting
			rec.detail = "Waiting for active sessions to finish"
			rec.since = now
			rec.forced = force
			queued++
		}
	}
	m.mu.Unlock()

	if queued > 0 {
		m.broadcast(ctx)
		select {
		case m.kick <- struct{}{}:
		default:
		}
	}
	return queued
}

// busyByWorkerAgent counts active chats and running tasks per (worker, agent).
func (m *agentUpdateMgr) busyByWorkerAgent(ctx context.Context) map[workerAgentKey]int {
	out := map[workerAgentKey]int{}
	workers, err := m.h.store.ListWorkers(ctx)
	if err != nil {
		return out
	}
	for _, w := range workers {
		if sessions, err := m.h.store.ListChatSessionsByWorker(ctx, w.ID); err == nil {
			for _, cs := range sessions {
				if cs.Status == protocol.ChatStatusWorking || cs.Status == protocol.ChatStatusAwaitingDecision {
					k := workerAgentKey{workerID: w.ID, agent: strings.ToLower(strings.TrimSpace(cs.Agent))}
					out[k]++
				}
			}
		}
	}
	if tasks, err := m.h.store.ListTasks(ctx, protocol.TaskStatusRunning, "", 500); err == nil {
		for _, t := range tasks {
			if t.WorkerID == "" || t.Agent == "" {
				continue
			}
			k := workerAgentKey{workerID: t.WorkerID, agent: strings.ToLower(strings.TrimSpace(t.Agent))}
			out[k]++
		}
	}
	return out
}

func (m *agentUpdateMgr) advance(ctx context.Context) {
	m.mu.Lock()
	if len(m.entries) == 0 {
		m.mu.Unlock()
		return
	}
	keys := make([]workerAgentKey, 0, len(m.entries))
	for k := range m.entries {
		keys = append(keys, k)
	}
	m.mu.Unlock()

	st := m.settings(ctx)
	drainDur := time.Duration(st.DrainMinutes) * time.Minute
	busy := m.busyByWorkerAgent(ctx)
	now := m.now().UTC()
	changed := false

	for _, k := range keys {
		m.mu.Lock()
		rec := m.entries[k]
		if rec == nil {
			m.mu.Unlock()
			continue
		}
		state, since, forced := rec.state, rec.since, rec.forced
		m.mu.Unlock()

		switch state {
		case FleetAgentUpdateUpdating:
			if now.Sub(since) > agentUpdateRunTimeout {
				m.mu.Lock()
				if cur := m.entries[k]; cur != nil && cur.state == FleetAgentUpdateUpdating {
					cur.state = FleetAgentUpdateFailed
					cur.detail = "agent CLI update timed out"
					cur.since = now
					changed = true
				}
				m.mu.Unlock()
			}
		case FleetAgentUpdateWaiting:
			if !m.h.IsWorkerConnected(k.workerID) {
				continue
			}
			nBusy := busy[k]
			pastDrain := drainDur > 0 && now.Sub(since) >= drainDur
			if nBusy > 0 && !forced && !pastDrain {
				continue
			}
			wc := m.h.workerConnFor(k.workerID)
			if wc == nil {
				continue
			}
			forceDrain := nBusy > 0 && (forced || pastDrain)
			m.mu.Lock()
			if cur := m.entries[k]; cur != nil {
				cur.state = FleetAgentUpdateUpdating
				cur.detail = "Upgrading " + k.agent
				cur.since = now
				cur.forced = false
			}
			m.mu.Unlock()
			if !m.h.sendWorkerJSON(wc, protocol.MsgWorkerAgentUpdate, protocol.WorkerAgentUpdate{
				Agent:        k.agent,
				Force:        forceDrain,
				GraceSeconds: 10,
			}) {
				m.mu.Lock()
				if cur := m.entries[k]; cur != nil {
					cur.state = FleetAgentUpdateFailed
					cur.detail = "worker send queue full"
					cur.since = now
				}
				m.mu.Unlock()
			}
			changed = true
		case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
			FleetAgentUpdateFailed, FleetAgentUpdateUnsupported:
		}
	}
	if changed {
		m.broadcast(ctx)
	}
}

func (m *agentUpdateMgr) onStatus(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerAgentUpdateStatus](env)
	if err != nil {
		return
	}
	agent := strings.ToLower(strings.TrimSpace(st.Agent))
	if agent == "" {
		return
	}
	now := m.now().UTC()
	key := workerAgentKey{workerID: wc.id, agent: agent}

	m.mu.Lock()
	rec := m.entries[key]
	if rec == nil {
		rec = &agentUpdateRecord{}
		m.entries[key] = rec
	}
	rec.method = st.Method
	if st.OldVersion != "" {
		rec.oldVersion = st.OldVersion
	}
	if st.NewVersion != "" {
		rec.newVersion = st.NewVersion
	}
	rec.since = now
	switch st.State {
	case protocol.AgentUpdateChecking, protocol.AgentUpdateUpdating:
		rec.state = FleetAgentUpdateUpdating
		rec.detail = "Upgrading via " + cmpOr(st.Method, "CLI")
	case protocol.AgentUpdateUpdated:
		rec.state = FleetAgentUpdateUpdated
		rec.detail = "Updated " + cmpOr(st.OldVersion, "?") + " -> " + cmpOr(st.NewVersion, "latest")
		rec.updatedAt = &now
	case protocol.AgentUpdateUpToDate:
		rec.state = FleetAgentUpdateUpToDate
		rec.detail = "Up to date"
		rec.updatedAt = &now
	case protocol.AgentUpdateUnsupported:
		rec.state = FleetAgentUpdateUnsupported
		rec.detail = st.Error
	case protocol.AgentUpdateFailed:
		rec.state = FleetAgentUpdateFailed
		rec.detail = st.Error
	}
	m.mu.Unlock()
	m.broadcast(ctx)
}

func (m *agentUpdateMgr) Status(ctx context.Context) AgentUpdateFleetStatus {
	st := m.settings(ctx)
	workers, _ := m.h.store.ListWorkers(ctx)
	busy := m.busyByWorkerAgent(ctx)
	out := AgentUpdateFleetStatus{
		Entries:  []AgentUpdateEntry{},
		Settings: st,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range workers {
		var tools map[string]string
		if w.FactsJSON != "" {
			var mf protocol.MachineFacts
			if err := json.Unmarshal([]byte(w.FactsJSON), &mf); err == nil {
				tools = mf.Tools
			}
		}
		for _, a := range w.Agents {
			agent := strings.ToLower(strings.TrimSpace(a))
			if agent == "" || agent == "mock" || agent == "shell" {
				continue
			}
			k := workerAgentKey{workerID: w.ID, agent: agent}
			ver := tools[agent]
			entry := AgentUpdateEntry{
				WorkerID:   w.ID,
				WorkerName: w.Name,
				Agent:      agent,
				Version:    ver,
				State:      FleetAgentUpdateIdle,
				Busy:       busy[k],
			}
			if rec := m.entries[k]; rec != nil {
				entry.State = rec.state
				entry.Method = rec.method
				entry.Detail = rec.detail
				entry.UpdatedAt = rec.updatedAt
				if rec.newVersion != "" {
					entry.Version = rec.newVersion
				}
			}
			out.Entries = append(out.Entries, entry)
		}
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		if out.Entries[i].WorkerName != out.Entries[j].WorkerName {
			return out.Entries[i].WorkerName < out.Entries[j].WorkerName
		}
		return out.Entries[i].Agent < out.Entries[j].Agent
	})
	return out
}

func (m *agentUpdateMgr) broadcast(ctx context.Context) {
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m.h.broadcastJSON(MsgAgentUpdateStatus, m.Status(bctx))
}

// REST API routes for fleet coding-agent CLI updates.
func (s *Server) registerAgentUpdateRoutes() {
	s.mux.Handle("GET /api/agent-updates", s.requireBrowserAuth(s.handleGetAgentUpdates))
	s.mux.Handle("POST /api/agent-updates/apply", s.requireBrowserAuth(s.handleApplyAgentUpdates))
	s.mux.Handle("PUT /api/agent-updates/settings", s.requireBrowserAuth(s.handlePutAgentUpdateSettings))
}

func (s *Server) handleGetAgentUpdates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}

func (s *Server) handleApplyAgentUpdates(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkerID string `json:"worker_id,omitempty"`
		Agent    string `json:"agent,omitempty"`
		Force    bool   `json:"force,omitempty"`
	}
	if r.ContentLength > 0 {
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	queued := s.hub.agentUpdates.enqueueFleet(r.Context(), body.WorkerID, body.Agent, body.Force)
	st := s.hub.agentUpdates.Status(r.Context())
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued":   queued,
		"entries":  st.Entries,
		"settings": st.Settings,
	})
}

func (s *Server) handlePutAgentUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body AgentUpdateSettings
	if !decodeJSON(w, r, &body) {
		return
	}
	if err := s.hub.agentUpdates.setSettings(r.Context(), body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.hub.agentUpdates.broadcast(r.Context())
	writeJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}
