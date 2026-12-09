package agentupdate

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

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
		if pol := machinePolicy(w); pol != nil && len(pol.AgentUpdatePin) > 0 {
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

// machinePolicy decodes a worker's stored policy (nil when none or unreadable).
func machinePolicy(w store.Worker) *protocol.MachinePolicy {
	if w.PolicyJSON == "" {
		return nil
	}
	var p protocol.MachinePolicy
	if err := json.Unmarshal([]byte(w.PolicyJSON), &p, protocol.JSONOptions); err != nil {
		return nil
	}
	return &p
}

// Settings are the fleet's agent update settings as stored, with their defaults.
func (s *Service) Settings(ctx context.Context) AgentUpdateSettings {
	saved, _ := s.store.GetAllSettings(ctx)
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

// SetSettings stores st, refusing an interval out of range or a pin that is not one.
func (s *Service) SetSettings(ctx context.Context, st AgentUpdateSettings) error {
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
	return s.store.SetSettings(ctx, map[string]string{
		agentUpdateEnabledSetting:  strconv.FormatBool(st.Enabled),
		agentUpdateIntervalSetting: strconv.Itoa(st.IntervalHours),
		agentUpdatePinSetting:      string(raw),
	})
}

// MachinePins are the pins in force on w (pushed to it with its directives, so its
// sessions run pinned agents with their own self-updaters off).
func (s *Service) MachinePins(ctx context.Context, w store.Worker) protocol.AgentPins {
	var own protocol.AgentPins
	if pol := machinePolicy(w); pol != nil {
		own = pol.AgentUpdatePin
	}
	out := s.Settings(ctx).Pin.Over(own)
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
// facts. s.mu is held.
func (s *Service) installedLocked(k workerAgentKey, tools map[string]string) string {
	if rec := s.entries[k]; rec != nil && rec.newVersion != "" {
		return rec.newVersion
	}
	return tools[string(k.agent)]
}

type errBadParam string

func (e errBadParam) Error() string { return string(e) }

// Closed reports whether (workerID, agent) should not accept new work because its
// upgrade is running there (the machine is checking, snapshotting or installing). A waiting upgrade doesn't close it: it waits for idle time,
// never for a drain.
func (s *Service) Closed(workerID, agent string) bool {
	a, ok := protocol.ParseAgentCLI(agent)
	if s == nil || workerID == "" || !ok {
		return false
	}
	key := workerAgentKey{workerID: workerID, agent: a}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.entries[key]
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

// Run checks the fleet for updates 2 minutes after it starts and every interval after
// that, and advances the queue every few seconds, until ctx ends.
func (s *Service) Run(ctx context.Context) {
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
			st := s.Settings(ctx)
			if st.Enabled {
				s.enqueueFleet(ctx, nil)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-next:
			st := s.Settings(ctx)
			if st.Enabled {
				s.enqueueFleet(ctx, nil)
			}
			next = time.After(time.Duration(st.IntervalHours) * time.Hour)
		case <-s.kick:
			s.advance(ctx)
		case <-tick.C:
			s.advance(ctx)
		}
	}
}

// enqueueFleet queues connected (worker, agent) pairs for a CLI update check (only the
// pairs only accepts, when set). A pair pinned at its installed version is never queued;
// one pinned to another version is queued to install that version.
func (s *Service) enqueueFleet(ctx context.Context, only func(workerAgentKey) bool) int {
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return 0
	}
	pins := newAgentPins(s.Settings(ctx), workers)
	now := s.now().UTC()
	queued := 0

	s.mu.Lock()
	for _, w := range workers {
		connected := s.links.Linked(w.ID)
		tools := workerTools(w)
		for _, agent := range updatableAgents(w) {
			key := workerAgentKey{workerID: w.ID, agent: agent}
			pin := pins.pin(w.ID, agent)
			s.pins[key] = pin
			if !connected || (only != nil && !only(key)) || pin.holds(s.installedLocked(key, tools)) {
				continue
			}
			rec := s.entries[key]
			if rec != nil && (rec.state == FleetAgentUpdateUpdating || rec.state == FleetAgentUpdateChecking) {
				continue
			}
			if rec == nil {
				rec = &agentUpdateRecord{}
				s.entries[key] = rec
			}
			rec.state = FleetAgentUpdateWaiting
			rec.version = pin.version
			rec.detail = "Waiting until no session runs " + string(agent)
			rec.since = now
			rec.notBefore = time.Time{}
			queued++
		}
	}
	s.mu.Unlock()

	if queued > 0 {
		s.broadcast(ctx)
		s.wake()
	}
	return queued
}

func (s *Service) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// busyByWorkerAgent counts active chats and running tasks per (worker, agent).
func (s *Service) busyByWorkerAgent(ctx context.Context) map[workerAgentKey]int {
	out := map[workerAgentKey]int{}
	workers, err := s.store.ListWorkers(ctx)
	if err != nil {
		return out
	}
	for _, w := range workers {
		if sessions, err := s.store.ListChatSessionsByWorker(ctx, w.ID); err == nil {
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
	if tasks, err := s.store.ListTasks(ctx, protocol.TaskStatusRunning, "", 500); err == nil {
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
func (s *Service) advance(ctx context.Context) {
	s.mu.Lock()
	if len(s.entries) == 0 {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	p := s.newAdvancePass(ctx)
	s.mu.Lock()
	sends, changed := s.planLocked(p)
	s.mu.Unlock()
	s.sendUpdates(sends, p.now)
	if changed {
		s.broadcast(ctx)
	}
}

// advancePass is what one advance pass reads before it changes any entry: the pairs in
// order, the hub's view of busy pairs, the machines' tools, pins and links, and the
// agents and machines an update runs on (which planLocked updates as it starts or ends
// one).
type advancePass struct {
	now           time.Time
	keys          []workerAgentKey
	busy          map[workerAgentKey]int
	tools         map[string]map[string]string
	pins          agentPins
	linked        map[string]bool
	runningAgent  map[protocol.AgentCLI]bool
	runningWorker map[string]bool
}

// updateSend is one update request advance sends once s.mu is released.
type updateSend struct {
	k       workerAgentKey
	version string
}

// newAdvancePass reads the store, then the entries (under s.mu), then the links (off
// it: the hub's lock is never taken under s.mu here).
func (s *Service) newAdvancePass(ctx context.Context) *advancePass {
	p := &advancePass{
		busy:          s.busyByWorkerAgent(ctx),
		now:           s.now().UTC(),
		tools:         map[string]map[string]string{},
		linked:        map[string]bool{},
		runningAgent:  map[protocol.AgentCLI]bool{},
		runningWorker: map[string]bool{},
	}
	workers, _ := s.store.ListWorkers(ctx)
	for _, w := range workers {
		p.tools[w.ID] = workerTools(w)
	}
	p.pins = newAgentPins(s.Settings(ctx), workers)

	s.mu.Lock()
	p.keys = make([]workerAgentKey, 0, len(s.entries))
	for k, rec := range s.entries {
		p.keys = append(p.keys, k)
		if rec.state == FleetAgentUpdateUpdating || rec.state == FleetAgentUpdateChecking {
			p.runningAgent[k.agent] = true
			p.runningWorker[k.workerID] = true
		}
	}
	s.mu.Unlock()
	slices.SortFunc(p.keys, func(a, b workerAgentKey) int {
		return cmp.Or(cmp.Compare(a.agent, b.agent), cmp.Compare(a.workerID, b.workerID))
	})
	for _, k := range p.keys {
		if _, seen := p.linked[k.workerID]; !seen {
			p.linked[k.workerID] = s.links.Linked(k.workerID)
		}
	}
	return p
}

// planLocked walks the pass's pairs in order: a running update past its deadline ends,
// and a waiting one starts when it may. It returns the requests to send and whether any
// entry changed. s.mu is held.
func (s *Service) planLocked(p *advancePass) (sends []updateSend, changed bool) {
	for _, k := range p.keys {
		rec := s.entries[k]
		if rec == nil {
			continue
		}
		switch rec.state {
		case FleetAgentUpdateUpdating, FleetAgentUpdateChecking:
			changed = p.expire(k, rec) || changed
		case FleetAgentUpdateWaiting:
			c, start := s.startLocked(p, k, rec)
			changed = c || changed
			if start {
				sends = append(sends, updateSend{k, rec.version})
			}
		case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate,
			FleetAgentUpdateFailed, FleetAgentUpdateUnsupported, FleetAgentUpdateRolledBack,
			FleetAgentUpdatePinned:
		}
	}
	return sends, changed
}

// expire ends a running update that has had no reply within agentUpdateRunTimeout: it
// fails on a machine still linked, and waits again on one that went away. It reports
// whether rec changed.
func (p *advancePass) expire(k workerAgentKey, rec *agentUpdateRecord) bool {
	if p.now.Sub(rec.since) <= agentUpdateRunTimeout {
		return false
	}
	p.runningAgent[k.agent], p.runningWorker[k.workerID] = false, false
	if !p.linked[k.workerID] {
		// The machine went away mid-update: not a verdict on the release.
		rec.state, rec.detail, rec.since = FleetAgentUpdateWaiting, "The machine disconnected during the update", p.now
		return true
	}
	rec.state, rec.detail, rec.since = FleetAgentUpdateFailed, "agent CLI update timed out", p.now
	return true
}

// startLocked starts a waiting update when nothing holds it back: a pin it is now at
// drops it from the queue, and an update of the same agent or on the same machine, a
// busy pair, a busy retry or a missing link keeps it waiting. It reports whether the
// entries changed and whether to send the request. s.mu is held.
func (s *Service) startLocked(p *advancePass, k workerAgentKey, rec *agentUpdateRecord) (changed, start bool) {
	// Pinned after it was queued: it leaves the queue and never starts.
	pin := p.pins.pin(k.workerID, k.agent)
	if pin.holds(s.installedLocked(k, p.tools[k.workerID])) {
		delete(s.entries, k)
		return true, false
	}
	rec.version = pin.version
	// The hub's view of the sessions is a first filter; the machine checks again
	// (its own sessions and every process of the agent) before it changes anything.
	if p.runningAgent[k.agent] || p.runningWorker[k.workerID] || p.busy[k] > 0 || p.now.Before(rec.notBefore) {
		return false, false
	}
	if !p.linked[k.workerID] {
		return false, false
	}
	rec.state, rec.detail, rec.since = FleetAgentUpdateChecking, "Asking the machine to update "+string(k.agent), p.now
	p.runningAgent[k.agent], p.runningWorker[k.workerID] = true, true
	return true, true
}

// sendUpdates sends the planned requests; one the machine's link did not take waits
// again, held back as after a busy answer.
func (s *Service) sendUpdates(sends []updateSend, now time.Time) {
	for _, sd := range sends {
		if s.links.Send(sd.k.workerID, protocol.MsgWorkerAgentUpdate, protocol.WorkerAgentUpdate{Agent: sd.k.agent, Version: sd.version}) != nil {
			s.mu.Lock()
			if cur := s.entries[sd.k]; cur != nil && cur.state == FleetAgentUpdateChecking {
				// Nothing reached the machine: try again on a later tick.
				cur.state, cur.detail, cur.since = FleetAgentUpdateWaiting, "The machine's send queue was full", now
				cur.notBefore = now.Add(agentUpdateBusyRetry)
			}
			s.mu.Unlock()
		}
	}
}

// onStatus takes a machine's progress or outcome of one agent update.
func (s *Service) onStatus(ctx context.Context, from fleet.Link, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerAgentUpdateStatus](env)
	if err != nil {
		return
	}
	agent, ok := protocol.ParseAgentCLI(string(st.Agent))
	if !ok {
		return
	}
	now := s.now().UTC()
	key := workerAgentKey{workerID: from.Machine, agent: agent}

	s.mu.Lock()
	rec := s.entries[key]
	if rec == nil {
		rec = &agentUpdateRecord{}
		s.entries[key] = rec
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
	autoPin := rec.apply(st, agent, now)
	s.mu.Unlock()
	if autoPin {
		// The machine keeps the version that works until someone changes the pin.
		s.autoPin(ctx, from.Machine, agent, st.OldVersion)
	}
	s.broadcast(ctx)
}

// apply sets the record's state and detail from the machine's report st on agent. It
// reports whether the machine rolled back, so the agent is to be pinned there.
func (rec *agentUpdateRecord) apply(st protocol.WorkerAgentUpdateStatus, agent protocol.AgentCLI, now time.Time) (autoPin bool) {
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
		return true
	}
	return false
}

// autoPin pins agent on one machine to version, the last known good one it rolled back
// to ("" holds whatever is installed), in the machine's policy, where the user sees and
// lifts it like any other pin.
func (s *Service) autoPin(ctx context.Context, workerID string, agent protocol.AgentCLI, version string) {
	wk, err := s.store.GetWorker(ctx, workerID)
	if err != nil {
		s.logger.Warn("agent rollback: pin failed", "worker_id", workerID, "agent", agent, "err", err)
		return
	}
	var prev protocol.MachinePolicy
	if pol := machinePolicy(wk); pol != nil {
		prev = *pol
	}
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
		err = s.store.SetWorkerPolicy(ctx, workerID, string(b))
	}
	if err != nil {
		s.logger.Warn("agent rollback: pin failed", "worker_id", workerID, "agent", agent, "err", err)
		return
	}
	if s.onPinsChanged != nil {
		s.onPinsChanged(ctx, wk, prev, next)
	}
}

// Status is the update state of every machine's agents that Syre updates, with the
// settings.
func (s *Service) Status(ctx context.Context) AgentUpdateFleetStatus {
	st := s.Settings(ctx)
	workers, _ := s.store.ListWorkers(ctx)
	pins := newAgentPins(st, workers)
	busy := s.busyByWorkerAgent(ctx)
	out := AgentUpdateFleetStatus{
		Entries:  []AgentUpdateEntry{},
		Settings: st,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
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
			if rec := s.entries[k]; rec != nil {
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

// PinsChanged follows a change to the fleet pins or a machine's policy: the status shows
// it now, a pair whose pin changed is queued at once (unpinned, it updates; pinned to a
// version, it installs it), and advance drops waiting pairs now held.
func (s *Service) PinsChanged(ctx context.Context) {
	st := s.Settings(ctx)
	workers, err := s.store.ListWorkers(ctx)
	if err == nil && st.Enabled {
		pins := newAgentPins(st, workers)
		s.mu.Lock()
		changed := map[workerAgentKey]bool{}
		for _, w := range workers {
			for _, agent := range updatableAgents(w) {
				k := workerAgentKey{workerID: w.ID, agent: agent}
				if pins.pin(w.ID, agent) != s.pins[k] {
					changed[k] = true
				}
			}
		}
		s.mu.Unlock()
		if len(changed) > 0 {
			s.enqueueFleet(ctx, func(k workerAgentKey) bool { return changed[k] })
		}
	}
	s.broadcast(ctx)
	s.wake()
}

func (s *Service) broadcast(ctx context.Context) {
	bctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.browsers.BroadcastJSON(MsgAgentUpdateStatus, s.Status(bctx))
}
