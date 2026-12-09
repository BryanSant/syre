package controller

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// agentUpdatePart is the Hub state of agent CLI updates and installs (agent_install.go).
type agentUpdatePart struct {
	agentUpdates  *agentUpdateMgr
	agentInstalls agentInstallState
}

// init creates the agent update state and registers its machine messages and link
// hooks: a new connection is a new syred state, so its install attempts start over and
// the agents the fleet wants are installed.
func (p *agentUpdatePart) init(h *Hub) {
	p.agentUpdates = newAgentUpdateMgr(h)
	h.dispatch.Handle(protocol.MsgWorkerAgentUpdateStatus, h.onConn(func(ctx context.Context, wc *workerConn, env protocol.Envelope) {
		h.agentUpdates.onStatus(ctx, wc, env)
	}))
	h.dispatch.Handle(protocol.MsgWorkerAgentInstallStatus, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.onWorkerAgentInstallStatus(wc, env)
	}))
	h.dispatch.Handle(protocol.MsgWorkerAgents, h.onConn(h.onWorkerAgents))
	h.dispatch.watchAs(partAgentUpdate, "", fleet.Watcher{
		Linked: h.onLinked(func(ctx context.Context, wc *workerConn) {
			h.agentInstalls.forget(wc.id)
			h.reconcileWorkerAgents(ctx, wc, wc.agents)
		}),
		Disconnected: func(_ context.Context, machine string) { h.agentInstalls.forget(machine) },
	})
}

// MsgAgentUpdateStatus (hub -> browser) carries AgentUpdateFleetStatus when it changes.
const MsgAgentUpdateStatus = "agent_update.status"

// FleetAgentUpdateState is the hub's tracked update state for one (worker, agent) pair.
type FleetAgentUpdateState string

const (
	FleetAgentUpdateIdle    FleetAgentUpdateState = "idle"
	FleetAgentUpdateWaiting FleetAgentUpdateState = "waiting"
	// FleetAgentUpdateChecking: the machine took the request and works out what to do.
	FleetAgentUpdateChecking    FleetAgentUpdateState = "checking"
	FleetAgentUpdateUpdating    FleetAgentUpdateState = "updating"
	FleetAgentUpdateUpdated     FleetAgentUpdateState = "updated"
	FleetAgentUpdateUpToDate    FleetAgentUpdateState = "up_to_date"
	FleetAgentUpdateFailed      FleetAgentUpdateState = "failed"
	FleetAgentUpdateUnsupported FleetAgentUpdateState = "unsupported"
	// FleetAgentUpdateRolledBack: the new version failed its health check there, the
	// machine restored the last known good one, and the hub pinned the agent to it on
	// that machine.
	FleetAgentUpdateRolledBack FleetAgentUpdateState = "rolled_back"
	// FleetAgentUpdatePinned: the agent is pinned (fleet-wide or on this machine) and is
	// at its pin: the installed version, or the version the pin names.
	FleetAgentUpdatePinned FleetAgentUpdateState = "pinned"
)

// AgentPinScope is where an agent's pin in force on a machine comes from.
type AgentPinScope string

const (
	AgentPinFleet   AgentPinScope = "fleet"
	AgentPinMachine AgentPinScope = "machine"
)

// Agent update settings (settings table).
const (
	agentUpdateEnabledSetting  = "agent_update.enabled"
	agentUpdateIntervalSetting = "agent_update.interval_hours"
	// agentUpdatePinSetting holds the fleet-wide pins, a JSON object (protocol.AgentPins).
	// Per machine, MachinePolicy.AgentUpdatePin replaces an agent's pin.
	agentUpdatePinSetting = "agent_update.pin"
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
	// Pin are the agents pinned on every machine ("" holds the installed version).
	Pin protocol.AgentPins `json:"pin"`
}

// AgentUpdateEntry is the status of one (worker, agent) pair.
type AgentUpdateEntry struct {
	WorkerID   string                     `json:"worker_id"`
	WorkerName string                     `json:"worker_name"`
	Agent      protocol.AgentCLI          `json:"agent"`
	Version    string                     `json:"version,omitempty"`
	State      FleetAgentUpdateState      `json:"state"`
	Method     protocol.AgentUpdateMethod `json:"method,omitempty"`
	Detail     string                     `json:"detail,omitempty"`
	Busy       int                        `json:"busy"`
	UpdatedAt  *time.Time                 `json:"updated_at,omitempty"`
	// PinScope says where the agent's pin on this machine comes from ("" when unpinned);
	// PinVersion is the version it names ("" holds the installed one).
	PinScope   AgentPinScope `json:"pin_scope,omitempty"`
	PinVersion string        `json:"pin_version,omitempty"`
}

// AgentUpdateFleetStatus is GET /api/agent-updates and MsgAgentUpdateStatus.
type AgentUpdateFleetStatus struct {
	Entries  []AgentUpdateEntry  `json:"entries"`
	Settings AgentUpdateSettings `json:"settings"`
}

type workerAgentKey struct {
	workerID string
	agent    protocol.AgentCLI
}

type agentUpdateRecord struct {
	state      FleetAgentUpdateState
	method     protocol.AgentUpdateMethod
	detail     string
	oldVersion string
	newVersion string
	// version is the pinned version the machine is asked to install ("" the latest).
	version   string
	since     time.Time
	updatedAt *time.Time
	// notBefore holds a waiting entry back after the machine reported it busy.
	notBefore time.Time
}

// agentPin is an agent's pin in force on one machine. The zero value is unpinned.
type agentPin struct {
	scope   AgentPinScope
	version string
}

func (p agentPin) pinned() bool { return p.scope != "" }

// holds reports whether the pin keeps an agent at installed: a pin with no version
// holds whatever is there, and one with a version holds it once it is installed.
func (p agentPin) holds(installed string) bool {
	return p.pinned() && (p.version == "" || protocol.SameVersion(p.version, installed))
}

// detail says what the pin does, for the status line.
func (p agentPin) detail() string {
	where := " on every machine"
	if p.scope == AgentPinMachine {
		where = " on this machine"
	}
	if p.version == "" {
		return "Pinned at the installed version" + where
	}
	return "Pinned to " + p.version + where
}

// agentPins are the pins in force: the fleet's (the settings) with each machine's own
// (its policy) over them.
type agentPins struct {
	fleet   protocol.AgentPins
	machine map[string]protocol.AgentPins
}

func newAgentPins(st AgentUpdateSettings, workers []store.Worker) agentPins {
	p := agentPins{fleet: st.Pin, machine: map[string]protocol.AgentPins{}}
	for _, w := range workers {
		if pol := workerPolicy(w); pol != nil && len(pol.AgentUpdatePin) > 0 {
			p.machine[w.ID] = pol.AgentUpdatePin
		}
	}
	return p
}

func (p agentPins) pin(workerID string, agent protocol.AgentCLI) agentPin {
	if v, ok := p.machine[workerID][agent]; ok {
		return agentPin{scope: AgentPinMachine, version: v}
	}
	if v, ok := p.fleet[agent]; ok {
		return agentPin{scope: AgentPinFleet, version: v}
	}
	return agentPin{}
}

// agentUpdateMgr schedules per-(worker, agent) coding-agent CLI upgrades across the
// fleet. Updates are automatic: the only way to keep a version is to pin it. An upgrade
// never stops a session: it waits until nothing on the machine runs the agent (the
// machine itself checks, and answers busy otherwise). While one runs, new dispatches of
// that agent avoid that machine; other agents there carry on.
type agentUpdateMgr struct {
	h *Hub

	mu      sync.Mutex
	entries map[workerAgentKey]*agentUpdateRecord
	// pins are the pins last seen per pair, so a pin change queues just the pairs it
	// changed (pinsChanged).
	pins map[workerAgentKey]agentPin
	now  func() time.Time
	kick chan struct{}
}

func newAgentUpdateMgr(h *Hub) *agentUpdateMgr {
	return &agentUpdateMgr{
		h:       h,
		entries: map[workerAgentKey]*agentUpdateRecord{},
		pins:    map[workerAgentKey]agentPin{},
		now:     time.Now,
		kick:    make(chan struct{}, 1),
	}
}

func (m *agentUpdateMgr) settings(ctx context.Context) AgentUpdateSettings {
	saved, _ := m.h.store.GetAllSettings(ctx)
	// On unless the user turned it off: only a stored "false" stops it.
	st := AgentUpdateSettings{
		Enabled:       saved[agentUpdateEnabledSetting] != "false",
		IntervalHours: defaultAgentUpdateIntervalHours,
		Pin:           protocol.AgentPins{},
	}
	if n, err := strconv.Atoi(saved[agentUpdateIntervalSetting]); err == nil && n >= 1 && n <= maxAgentUpdateIntervalHours {
		st.IntervalHours = n
	}
	if raw := saved[agentUpdatePinSetting]; raw != "" {
		var pins protocol.AgentPins
		if err := json.Unmarshal([]byte(raw), &pins); err == nil {
			for a, v := range pins {
				if a.Valid() && protocol.ValidPinVersion(v) {
					st.Pin[a] = v
				}
			}
		}
	}
	return st
}

func (m *agentUpdateMgr) setSettings(ctx context.Context, st AgentUpdateSettings) error {
	if st.IntervalHours < 1 || st.IntervalHours > maxAgentUpdateIntervalHours {
		return errBadParam("interval_hours must be between 1 and 168")
	}
	if err := st.Pin.Validate(); err != nil {
		return errBadParam("pin: " + err.Error())
	}
	pins := st.Pin
	if pins == nil {
		pins = protocol.AgentPins{}
	}
	raw, err := json.Marshal(pins, json.Deterministic(true))
	if err != nil {
		return err
	}
	return m.h.store.SetSettings(ctx, map[string]string{
		agentUpdateEnabledSetting:  strconv.FormatBool(st.Enabled),
		agentUpdateIntervalSetting: strconv.Itoa(st.IntervalHours),
		agentUpdatePinSetting:      string(raw),
	})
}

// machinePins are the pins in force on w (pushed to it with its directives, so its
// sessions run pinned agents with their own self-updaters off).
func (m *agentUpdateMgr) machinePins(ctx context.Context, w store.Worker) protocol.AgentPins {
	var own protocol.AgentPins
	if pol := workerPolicy(w); pol != nil {
		own = pol.AgentUpdatePin
	}
	out := m.settings(ctx).Pin.Over(own)
	if len(out) == 0 {
		return nil
	}
	return out
}

// updatableAgents are w's agents that Syre updates (AgentCLIs), each once.
func updatableAgents(w store.Worker) []protocol.AgentCLI {
	out := make([]protocol.AgentCLI, 0, len(w.Agents))
	for _, name := range w.Agents {
		if a, ok := protocol.ParseAgentCLI(name); ok && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// workerTools are the tool versions w last reported in its facts.
func workerTools(w store.Worker) map[string]string {
	if w.FactsJSON == "" {
		return nil
	}
	var mf protocol.MachineFacts
	if err := json.Unmarshal([]byte(w.FactsJSON), &mf); err != nil {
		return nil
	}
	return mf.Tools
}

// installedLocked is the version of the pair's agent as last known: what the machine
// reported in an update status (newer than its facts, which refresh after it), else its
// facts. m.mu is held.
func (m *agentUpdateMgr) installedLocked(k workerAgentKey, tools map[string]string) string {
	if rec := m.entries[k]; rec != nil && rec.newVersion != "" {
		return rec.newVersion
	}
	return tools[string(k.agent)]
}

type errBadParam string

func (e errBadParam) Error() string { return string(e) }

// closed reports whether (workerID, agent) should not accept new work because its
// upgrade is running there (the machine is checking, snapshotting or installing). A waiting upgrade doesn't close it: it waits for idle time,
// never for a drain.
func (m *agentUpdateMgr) closed(workerID, agent string) bool {
	a, ok := protocol.ParseAgentCLI(agent)
	if m == nil || workerID == "" || !ok {
		return false
	}
	key := workerAgentKey{workerID: workerID, agent: a}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.entries[key]
	if rec == nil {
		return false
	}
	switch rec.state {
	case FleetAgentUpdateChecking, FleetAgentUpdateUpdating:
		return true
	case FleetAgentUpdateIdle, FleetAgentUpdateWaiting, FleetAgentUpdateUpdated,
		FleetAgentUpdateUpToDate, FleetAgentUpdateFailed, FleetAgentUpdateUnsupported,
		FleetAgentUpdateRolledBack, FleetAgentUpdatePinned:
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
				m.enqueueFleet(ctx, nil)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-next:
			st := m.settings(ctx)
			if st.Enabled {
				m.enqueueFleet(ctx, nil)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-m.kick:
			m.advance(ctx)
		case <-tick.C:
			m.advance(ctx)
		}
	}
}

// enqueueFleet queues connected (worker, agent) pairs for a CLI update check (only the
// pairs only accepts, when set). A pair pinned at its installed version is never queued;
// one pinned to another version is queued to install that version.
func (m *agentUpdateMgr) enqueueFleet(ctx context.Context, only func(workerAgentKey) bool) int {
	workers, err := m.h.store.ListWorkers(ctx)
	if err != nil {
		return 0
	}
	pins := newAgentPins(m.settings(ctx), workers)
	now := m.now().UTC()
	queued := 0

	m.mu.Lock()
	for _, w := range workers {
		connected := m.h.IsWorkerConnected(w.ID)
		tools := workerTools(w)
		for _, agent := range updatableAgents(w) {
			key := workerAgentKey{workerID: w.ID, agent: agent}
			pin := pins.pin(w.ID, agent)
			m.pins[key] = pin
			if !connected || (only != nil && !only(key)) || pin.holds(m.installedLocked(key, tools)) {
				continue
			}
			rec := m.entries[key]
			if rec != nil && (rec.state == FleetAgentUpdateUpdating || rec.state == FleetAgentUpdateChecking) {
				continue
			}
			if rec == nil {
				rec = &agentUpdateRecord{}
				m.entries[key] = rec
			}
			rec.state = FleetAgentUpdateWaiting
			rec.version = pin.version
			rec.detail = "Waiting until no session runs " + string(agent)
			rec.since = now
			rec.notBefore = time.Time{}
			queued++
		}
	}
	m.mu.Unlock()

	if queued > 0 {
		m.broadcast(ctx)
		m.wake()
	}
	return queued
}

func (m *agentUpdateMgr) wake() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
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
				if cs.Status != protocol.ChatStatusWorking && cs.Status != protocol.ChatStatusAwaitingDecision {
					continue
				}
				if a, ok := protocol.ParseAgentCLI(cs.Agent); ok {
					out[workerAgentKey{workerID: w.ID, agent: a}]++
				}
			}
		}
	}
	if tasks, err := m.h.store.ListTasks(ctx, protocol.TaskStatusRunning, "", 500); err == nil {
		for _, t := range tasks {
			if a, ok := protocol.ParseAgentCLI(t.Agent); ok && t.WorkerID != "" {
				out[workerAgentKey{workerID: t.WorkerID, agent: a}]++
			}
		}
	}
	return out
}

// advance starts the waiting updates it may: at most one running per agent across the
// fleet and one per machine, so a release reaches machines one at a time and no machine
// runs two installers at once. A machine whose new version fails its health check rolls
// back and is pinned to its last known good version there; the others carry on.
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
	// The connections are read before m.mu is taken: the hub's lock is never taken under
	// m.mu.
	conns := map[string]*workerConn{}
	m.h.mu.RLock()
	for id, wc := range m.h.workers {
		conns[id] = wc
	}
	m.h.mu.RUnlock()
	workers, _ := m.h.store.ListWorkers(ctx)
	tools := map[string]map[string]string{}
	for _, w := range workers {
		tools[w.ID] = workerTools(w)
	}
	pins := newAgentPins(m.settings(ctx), workers)

	m.mu.Lock()
	keys := make([]workerAgentKey, 0, len(m.entries))
	runningAgent := map[protocol.AgentCLI]bool{}
	runningWorker := map[string]bool{}
	for k, rec := range m.entries {
		keys = append(keys, k)
		if rec.state == FleetAgentUpdateUpdating || rec.state == FleetAgentUpdateChecking {
			runningAgent[k.agent] = true
			runningWorker[k.workerID] = true
		}
	}
	m.mu.Unlock()
	slices.SortFunc(keys, func(a, b workerAgentKey) int {
		return cmp.Or(cmp.Compare(a.agent, b.agent), cmp.Compare(a.workerID, b.workerID))
	})

	type send struct {
		wc      *workerConn
		k       workerAgentKey
		version string
	}
	var sends []send
	m.mu.Lock()
	for _, k := range keys {
		rec := m.entries[k]
		if rec == nil {
			continue
		}
		switch rec.state {
		case FleetAgentUpdateUpdating, FleetAgentUpdateChecking:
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
		case FleetAgentUpdateWaiting:
			// Pinned after it was queued: it leaves the queue and never starts.
			pin := pins.pin(k.workerID, k.agent)
			if pin.holds(m.installedLocked(k, tools[k.workerID])) {
				delete(m.entries, k)
				changed = true
				continue
			}
			rec.version = pin.version
			// The hub's view of the sessions is a first filter; the machine checks again
			// (its own sessions and every process of the agent) before it changes anything.
			if runningAgent[k.agent] || runningWorker[k.workerID] || busy[k] > 0 || now.Before(rec.notBefore) {
				continue
			}
			wc := conns[k.workerID]
			if wc == nil {
				continue
			}
			rec.state, rec.detail, rec.since = FleetAgentUpdateChecking, "Asking the machine to update "+string(k.agent), now
			runningAgent[k.agent], runningWorker[k.workerID] = true, true
			sends = append(sends, send{wc, k, rec.version})
			changed = true
		case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
			FleetAgentUpdateFailed, FleetAgentUpdateUnsupported, FleetAgentUpdateRolledBack,
			FleetAgentUpdatePinned:
		}
	}
	m.mu.Unlock()

	for _, sd := range sends {
		if !m.h.sendWorkerJSON(sd.wc, protocol.MsgWorkerAgentUpdate, protocol.WorkerAgentUpdate{Agent: sd.k.agent, Version: sd.version}) {
			m.mu.Lock()
			if cur := m.entries[sd.k]; cur != nil && cur.state == FleetAgentUpdateChecking {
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

func (m *agentUpdateMgr) onStatus(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerAgentUpdateStatus](env)
	if err != nil {
		return
	}
	agent, ok := protocol.ParseAgentCLI(string(st.Agent))
	if !ok {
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
	if st.Method != "" {
		rec.method = st.Method
	}
	if st.OldVersion != "" {
		rec.oldVersion = st.OldVersion
	}
	if st.NewVersion != "" {
		rec.newVersion = st.NewVersion
	}
	rec.since = now
	autoPin := false
	switch st.State {
	case protocol.AgentUpdateChecking:
		rec.state = FleetAgentUpdateChecking
		rec.detail = "Checking for an update"
	case protocol.AgentUpdateUpdating:
		rec.state = FleetAgentUpdateUpdating
		rec.detail = "Updating via " + cmp.Or(string(st.Method), "CLI")
		if rec.version != "" {
			rec.detail = "Installing " + rec.version + " via " + cmp.Or(string(st.Method), "CLI")
		}
	case protocol.AgentUpdateBusy:
		rec.state = FleetAgentUpdateWaiting
		rec.detail = "Waiting: " + cmp.Or(st.Error, "the machine is running "+string(agent))
		rec.notBefore = now.Add(agentUpdateBusyRetry)
	case protocol.AgentUpdateUpdated:
		rec.state = FleetAgentUpdateUpdated
		rec.detail = "Updated " + cmp.Or(st.OldVersion, "?") + " -> " + cmp.Or(st.NewVersion, "latest")
		rec.updatedAt = &now
	case protocol.AgentUpdateUpToDate:
		rec.state = FleetAgentUpdateUpToDate
		rec.detail = "Up to date"
		rec.updatedAt = &now
	case protocol.AgentUpdatePinned:
		rec.state = FleetAgentUpdatePinned
		rec.detail = "Pinned to " + cmp.Or(st.NewVersion, st.OldVersion)
		rec.updatedAt = &now
	case protocol.AgentUpdateUnsupported:
		rec.state = FleetAgentUpdateUnsupported
		rec.detail = st.Error
	case protocol.AgentUpdateFailed:
		rec.state = FleetAgentUpdateFailed
		rec.detail = st.Error
	case protocol.AgentUpdateRolledBack:
		rec.state = FleetAgentUpdateRolledBack
		rec.detail = "Rolled back to " + cmp.Or(st.OldVersion, "the last known good version") +
			" and pinned it on this machine: " + cmp.Or(st.NewVersion, "the new version") + " " + cmp.Or(st.Error, "failed its health check")
		rec.newVersion = st.OldVersion
		rec.updatedAt = &now
		autoPin = true
	}
	m.mu.Unlock()
	if autoPin {
		// The machine keeps the version that works until someone changes the pin.
		m.autoPin(ctx, wc.id, agent, st.OldVersion)
	}
	m.broadcast(ctx)
}

// autoPin pins agent on one machine to version, the last known good one it rolled back
// to ("" holds whatever is installed), in the machine's policy, where the user sees and
// lifts it like any other pin.
func (m *agentUpdateMgr) autoPin(ctx context.Context, workerID string, agent protocol.AgentCLI, version string) {
	wk, err := m.h.store.GetWorker(ctx, workerID)
	if err != nil {
		m.h.logger.Warn("agent rollback: pin failed", "worker_id", workerID, "agent", agent, "err", err)
		return
	}
	prev := policyOrEmpty(workerPolicy(wk))
	next := prev
	next.AgentUpdatePin = maps.Clone(prev.AgentUpdatePin)
	if next.AgentUpdatePin == nil {
		next.AgentUpdatePin = protocol.AgentPins{}
	}
	if !protocol.ValidPinVersion(version) {
		version = ""
	}
	next.AgentUpdatePin[agent] = version
	b, err := json.Marshal(next, protocol.JSONOptions)
	if err == nil {
		err = m.h.store.SetWorkerPolicy(ctx, workerID, string(b))
	}
	if err != nil {
		m.h.logger.Warn("agent rollback: pin failed", "worker_id", workerID, "agent", agent, "err", err)
		return
	}
	m.h.afterPolicyChanged(ctx, wk, prev, next)
}

func (m *agentUpdateMgr) Status(ctx context.Context) AgentUpdateFleetStatus {
	st := m.settings(ctx)
	workers, _ := m.h.store.ListWorkers(ctx)
	pins := newAgentPins(st, workers)
	busy := m.busyByWorkerAgent(ctx)
	out := AgentUpdateFleetStatus{
		Entries:  []AgentUpdateEntry{},
		Settings: st,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range workers {
		tools := workerTools(w)
		for _, agent := range updatableAgents(w) {
			k := workerAgentKey{workerID: w.ID, agent: agent}
			pin := pins.pin(w.ID, agent)
			entry := AgentUpdateEntry{
				WorkerID:   w.ID,
				WorkerName: w.Name,
				Agent:      agent,
				Version:    tools[string(agent)],
				State:      FleetAgentUpdateIdle,
				Busy:       busy[k],
				PinScope:   pin.scope,
				PinVersion: pin.version,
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
			// A running update finishes and a rollback stays in view; otherwise a pin
			// the agent is at is what shows.
			switch entry.State {
			case FleetAgentUpdateChecking, FleetAgentUpdateUpdating, FleetAgentUpdateRolledBack:
			case FleetAgentUpdateIdle, FleetAgentUpdateWaiting, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
				FleetAgentUpdateFailed, FleetAgentUpdateUnsupported, FleetAgentUpdatePinned:
				if pin.holds(entry.Version) {
					entry.State, entry.Detail = FleetAgentUpdatePinned, pin.detail()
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

// pinsChanged follows a change to the fleet pins or a machine's policy: the status shows
// it now, a pair whose pin changed is queued at once (unpinned, it updates; pinned to a
// version, it installs it), and advance drops waiting pairs now held.
func (m *agentUpdateMgr) pinsChanged(ctx context.Context) {
	st := m.settings(ctx)
	workers, err := m.h.store.ListWorkers(ctx)
	if err == nil && st.Enabled {
		pins := newAgentPins(st, workers)
		m.mu.Lock()
		changed := map[workerAgentKey]bool{}
		for _, w := range workers {
			for _, agent := range updatableAgents(w) {
				k := workerAgentKey{workerID: w.ID, agent: agent}
				if pins.pin(w.ID, agent) != m.pins[k] {
					changed[k] = true
				}
			}
		}
		m.mu.Unlock()
		if len(changed) > 0 {
			m.enqueueFleet(ctx, func(k workerAgentKey) bool { return changed[k] })
		}
	}
	m.broadcast(ctx)
	m.wake()
}

func (m *agentUpdateMgr) broadcast(ctx context.Context) {
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m.h.broadcastJSON(MsgAgentUpdateStatus, m.Status(bctx))
}

// REST API routes for fleet coding-agent CLI updates.
func (s *Server) registerAgentUpdateRoutes() {
	s.mux.Handle("GET /api/agent-updates", s.requireBrowserAuth(s.handleGetAgentUpdates))
	s.mux.Handle("PUT /api/agent-updates/settings", s.requireBrowserAuth(s.handlePutAgentUpdateSettings))
	s.mux.Handle("POST /api/workers/{id}/agents/{agent}/install", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleInstallAgent)))
}

func (s *Server) handleGetAgentUpdates(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}

func (s *Server) handlePutAgentUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body AgentUpdateSettings
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := s.hub.agentUpdates.setSettings(r.Context(), body); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Every machine learns the pins now in force there (its sessions' self-updaters).
	if workers, err := s.store.ListWorkers(r.Context()); err == nil {
		for _, wk := range workers {
			s.hub.pushMachineDirectives(r.Context(), wk.ID)
		}
	}
	s.hub.agentUpdates.pinsChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}
