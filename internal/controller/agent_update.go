package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"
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
)

const (
	defaultAgentUpdateIntervalHours = 6
	maxAgentUpdateIntervalHours     = 168
	agentUpdateFirstCheck           = 2 * time.Minute
	agentUpdateTick                 = 5 * time.Second
	agentUpdateRunTimeout           = 6 * time.Minute
	// agentUpdateBusyRetry is how long a (machine, agent) the machine reported busy waits
	// before it is asked again.
	agentUpdateBusyRetry = 5 * time.Minute
)

// AgentUpdateSettings are the user-configurable fleet agent CLI auto-update settings.
type AgentUpdateSettings struct {
	Enabled       bool `json:"enabled"`
	IntervalHours int  `json:"interval_hours"`
}

// AgentUpdateEntry is the status of one (worker, agent) pair.
type AgentUpdateEntry struct {
	WorkerID   string                     `json:"worker_id"`
	WorkerName string                     `json:"worker_name"`
	Agent      string                     `json:"agent"`
	Version    string                     `json:"version,omitempty"`
	State      FleetAgentUpdateState      `json:"state"`
	Method     protocol.AgentUpdateMethod `json:"method,omitempty"`
	Detail     string                     `json:"detail,omitempty"`
	Busy       int                        `json:"busy"`
	UpdatedAt  *time.Time                 `json:"updated_at,omitempty"`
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
	method     protocol.AgentUpdateMethod
	detail     string
	oldVersion string
	newVersion string
	since      time.Time
	updatedAt  *time.Time
	// notBefore holds a waiting entry back after the machine reported it busy.
	notBefore time.Time
}

// agentUpdateMgr schedules per-(worker, agent) coding-agent CLI upgrades across the
// fleet. An upgrade never stops a session: it waits until nothing on the machine runs the
// agent (the machine itself checks, and answers busy otherwise). While one runs, new
// dispatches of that agent avoid that machine; other agents there carry on.
type agentUpdateMgr struct {
	h *Hub

	mu      sync.Mutex
	entries map[workerAgentKey]*agentUpdateRecord
	// held stops an agent's rollout after its update failed on a machine (the reason,
	// naming the machine): a broken release reaches one machine, not the fleet. Only an
	// explicit apply (POST /api/agent-updates/apply) lifts it.
	held map[string]string
	now  func() time.Time
	kick chan struct{}
}

func newAgentUpdateMgr(h *Hub) *agentUpdateMgr {
	return &agentUpdateMgr{
		h:       h,
		entries: map[workerAgentKey]*agentUpdateRecord{},
		held:    map[string]string{},
		now:     time.Now,
		kick:    make(chan struct{}, 1),
	}
}

func (m *agentUpdateMgr) settings(ctx context.Context) AgentUpdateSettings {
	saved, _ := m.h.store.GetAllSettings(ctx)
	// Off until the user turns it on: it runs installers on every machine.
	st := AgentUpdateSettings{
		Enabled:       saved[agentUpdateEnabledSetting] == "true",
		IntervalHours: defaultAgentUpdateIntervalHours,
	}
	if n, err := strconv.Atoi(saved[agentUpdateIntervalSetting]); err == nil && n >= 1 && n <= maxAgentUpdateIntervalHours {
		st.IntervalHours = n
	}
	return st
}

func (m *agentUpdateMgr) setSettings(ctx context.Context, st AgentUpdateSettings) error {
	if st.IntervalHours < 1 || st.IntervalHours > maxAgentUpdateIntervalHours {
		return errBadParam("interval_hours must be between 1 and 168")
	}
	return m.h.store.SetSettings(ctx, map[string]string{
		agentUpdateEnabledSetting:  strconv.FormatBool(st.Enabled),
		agentUpdateIntervalSetting: strconv.Itoa(st.IntervalHours),
	})
}

type errBadParam string

func (e errBadParam) Error() string { return string(e) }

// closed reports whether (workerID, agent) should not accept new work because its
// upgrade is running there. A waiting upgrade doesn't close it: it waits for idle time,
// never for a drain.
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
	case FleetAgentUpdateUpdating:
		return true
	case FleetAgentUpdateIdle, FleetAgentUpdateWaiting, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
		FleetAgentUpdateFailed, FleetAgentUpdateUnsupported:
		return false
	}
	return false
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

// enqueueFleet queues connected (worker, agent) pairs for a CLI update check. explicit
// (the user asked, through the API) lifts the hold on the agents it queues; the
// scheduled check leaves a held agent waiting.
func (m *agentUpdateMgr) enqueueFleet(ctx context.Context, filterWorker, filterAgent string, explicit bool) int {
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
			if explicit {
				delete(m.held, agent)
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
			rec.detail = "Waiting until no session runs " + agent
			rec.since = now
			rec.notBefore = time.Time{}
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

// advance starts the waiting updates it may: at most one running per agent across the
// fleet and one per machine, so a release reaches machines one at a time (a failure
// holds the rest, onStatus) and no machine runs two installers at once.
func (m *agentUpdateMgr) advance(ctx context.Context) {
	m.mu.Lock()
	if len(m.entries) == 0 {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	busy := m.busyByWorkerAgent(ctx)
	now := m.now().UTC()
	changed := false
	// The connections and names are read before m.mu is taken: the hub's lock is never
	// taken under m.mu.
	conns := map[string]*workerConn{}
	m.h.mu.RLock()
	for id, wc := range m.h.workers {
		conns[id] = wc
	}
	m.h.mu.RUnlock()
	names := map[string]string{}
	if workers, err := m.h.store.ListWorkers(ctx); err == nil {
		for _, w := range workers {
			names[w.ID] = cmp.Or(w.Name, w.ID)
		}
	}

	m.mu.Lock()
	keys := make([]workerAgentKey, 0, len(m.entries))
	runningAgent := map[string]bool{}
	runningWorker := map[string]bool{}
	for k, rec := range m.entries {
		keys = append(keys, k)
		if rec.state == FleetAgentUpdateUpdating {
			runningAgent[k.agent] = true
			runningWorker[k.workerID] = true
		}
	}
	m.mu.Unlock()
	slices.SortFunc(keys, func(a, b workerAgentKey) int {
		return cmp.Or(cmp.Compare(a.agent, b.agent), cmp.Compare(a.workerID, b.workerID))
	})

	type send struct {
		wc *workerConn
		k  workerAgentKey
	}
	var sends []send
	m.mu.Lock()
	for _, k := range keys {
		rec := m.entries[k]
		if rec == nil {
			continue
		}
		switch rec.state {
		case FleetAgentUpdateUpdating:
			if now.Sub(rec.since) <= agentUpdateRunTimeout {
				continue
			}
			changed = true
			runningAgent[k.agent], runningWorker[k.workerID] = false, false
			if conns[k.workerID] == nil {
				// The machine went away mid-update: not a verdict on the release.
				rec.state, rec.detail, rec.since = FleetAgentUpdateWaiting, "The machine disconnected during the update", now
				continue
			}
			rec.state, rec.detail, rec.since = FleetAgentUpdateFailed, "agent CLI update timed out", now
			m.held[k.agent] = k.agent + " update timed out on " + cmp.Or(names[k.workerID], k.workerID)
		case FleetAgentUpdateWaiting:
			if reason := m.held[k.agent]; reason != "" {
				if d := "Held: " + reason; rec.detail != d {
					rec.detail = d
					changed = true
				}
				continue
			}
			// The hub's view of the sessions is a first filter; the machine checks again
			// (its own sessions and every process of the agent) before it changes anything.
			if runningAgent[k.agent] || runningWorker[k.workerID] || busy[k] > 0 || now.Before(rec.notBefore) {
				continue
			}
			wc := conns[k.workerID]
			if wc == nil {
				continue
			}
			rec.state, rec.detail, rec.since = FleetAgentUpdateUpdating, "Upgrading "+k.agent, now
			runningAgent[k.agent], runningWorker[k.workerID] = true, true
			sends = append(sends, send{wc, k})
			changed = true
		case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
			FleetAgentUpdateFailed, FleetAgentUpdateUnsupported:
		}
	}
	m.mu.Unlock()

	for _, sd := range sends {
		if !m.h.sendWorkerJSON(sd.wc, protocol.MsgWorkerAgentUpdate, protocol.WorkerAgentUpdate{Agent: sd.k.agent}) {
			m.mu.Lock()
			if cur := m.entries[sd.k]; cur != nil && cur.state == FleetAgentUpdateUpdating {
				// Nothing reached the machine: try again on a later tick.
				cur.state, cur.detail, cur.since = FleetAgentUpdateWaiting, "The machine's send queue was full", now
				cur.notBefore = now.Add(agentUpdateBusyRetry)
			}
			m.mu.Unlock()
		}
	}
	if changed {
		m.broadcast(ctx)
	}
}

// workerName names a machine for a hold reason (its id when it has no name).
func (m *agentUpdateMgr) workerName(ctx context.Context, workerID string) string {
	if w, err := m.h.store.GetWorker(ctx, workerID); err == nil && w.Name != "" {
		return w.Name
	}
	return workerID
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
	name := m.workerName(ctx, wc.id)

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
	case protocol.AgentUpdateUpdating:
		rec.state = FleetAgentUpdateUpdating
		rec.detail = "Upgrading via " + cmpOr(string(st.Method), "CLI")
	case protocol.AgentUpdateBusy:
		rec.state = FleetAgentUpdateWaiting
		rec.detail = "Waiting: " + cmpOr(st.Error, "the machine is running "+agent)
		rec.notBefore = now.Add(agentUpdateBusyRetry)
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
		// Hold the rollout: the other machines keep the version that works until the
		// user looks and applies again.
		m.held[agent] = agent + " update failed on " + name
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
	}
	if r.ContentLength > 0 {
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	queued := s.hub.agentUpdates.enqueueFleet(r.Context(), body.WorkerID, body.Agent, true)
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
