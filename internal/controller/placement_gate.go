package controller

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/capacity"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/policy"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// One placement decision (HUB-03, SCHED-07, SCHED-08; docs/design/autopilot.md,
// "Placement, slots and admission"). Every path that puts work on a machine asks the
// same three things, implemented once here:
//
//   - placementFleet: which machines may take new work at all (connected, online, not
//     drained or updating, not paused or drained by a directive) and any explicit user
//     concurrency cap from machine policy max_sessions (unless lifted by a policy
//     override) or machine.throttle directives (0 means unbounded: the machine's measured
//     load and headroom decide).
//   - slotUse: each machine's actively working sessions, whatever started them.
//   - gate: may this work start on this machine now, and if not, why and whether the
//     scheduler should look again when the machine reports (a wait).
//
// The paths are DispatchTask (PTY or agent chat), the queued-task scheduler
// (SchedulePending), the factory domains' queues (fleet_dispatch.go), the issue
// scheduler (scheduleDispatchableIssues) and its preview (buildQueue). They differ only in who asks (placementAsk.automatic) and in
// the work (its class, hold text, launch reserve), never in the rules.

// placementAsk is who asks to start work and what the work is.
type placementAsk struct {
	// automatic is work no person started now: the scheduler's issue runs, the
	// Orchestrator's and agents' dispatches, and a queued task whose cause was not the
	// user. Holds and admission (Syre Share, the RAM, disk and load hold
	// bands, shed cooldown, launch pacing) apply to automatic work only, as does the
	// machine policy's in-use rule: they protect the user's machines from work nobody
	// asked for just now. Work a person starts (a terminal, a session, a task they
	// queued, a pipeline run they start: fleet.Ask.ByPerson) is held only by the machine's policy and any concurrency cap the user set
	// (max_sessions, a throttle), the limits that apply to every piece of work.
	automatic bool
	// work is the work class the machine policy checks (protocol.Work*): its role and
	// allowed_work, whose defaults come from the role (policy.DefaultAllowedWork). Agent
	// work (chat, task, issue) never goes to a serving machine, pipeline runs only where
	// pipeline is allowed, deploys only where deploy is. subject names it in the policy
	// block counters.
	work, subject string
	// hold is what the holds are checked against (the task, its chat, its text); the
	// gate fills in the machine.
	hold holdCheck
	// reserveMB is the work's launch reserve: its expected peak (0: the unknown class).
	reserveMB int
}

// gateVerdict is the gate's answer for one machine.
type gateVerdict struct {
	// reason says why the work may not start here ("" admits it).
	reason string
	// slots is the ceiling the scorer weighs the machine's use against.
	slots int
	// hold and policy are set when a hold or the machine policy refused the work (work
	// pinned to the machine reports them instead of waiting).
	hold   *store.Hold
	policy *policy.Violation
	// wait marks a refusal the machine's own reports can end (a slot frees, headroom
	// returns, a pace window or cooldown ends, quiet hours end): the scheduler checks
	// the machine again on its next heartbeat, and at opensAt when that is set.
	wait    bool
	opensAt time.Time
	// holdLift and policyLift are the overrides that let the work through: they count
	// as used once it starts.
	holdLift, policyLift *store.Override
}

// placementFleet is the fleet as placement sees it now.
type placementFleet struct {
	// all is every machine (a machine named outside a chat's scope is refused by name).
	all []store.Worker
	// workers may take new work.
	workers []store.Worker
	// occupied counts active managed sessions on each machine (slotUse), plus work
	// started since the snapshot.
	occupied map[string]int
	// explicitCap holds an optional user-set concurrency cap per machine from policy
	// max_sessions (unless lifted) or machine.throttle directives (0 = unbounded).
	explicitCap map[string]int
	// dropped are the machines that take no new work now, and why.
	dropped []fleetapi.Rejection
	// holds are the active holds at the snapshot.
	holds []store.Hold
}

// placementFleet snapshots the fleet for placement.
func (h *Hub) placementFleet(ctx context.Context) (placementFleet, error) {
	all, err := h.store.ListWorkers(ctx)
	if err != nil {
		return placementFleet{}, err
	}
	return h.fleetOf(ctx, all), nil
}

// fleetOf is the placement view of the machines in all.
func (h *Hub) fleetOf(ctx context.Context, all []store.Worker) placementFleet {
	f := placementFleet{all: all}
	open := make([]store.Worker, 0, len(all))
	for _, w := range all {
		why := ""
		switch {
		case w.Status != store.WorkerOnline || !h.IsWorkerConnected(w.ID):
			why = "offline"
		case w.Drained:
			// Work pinned to a drained machine waits in the queue until it is undrained.
			why = "drained"
		case h.updates.Closed(w.ID):
			// Updating Syre (internal/fleetupdate): new work waits until it is back on the new version.
			why = "updating"
		}
		if why != "" {
			f.dropped = append(f.dropped, fleetapi.Rejection{WorkerID: w.ID, WorkerName: w.Name, Reason: why})
			continue
		}
		open = append(open, w)
	}
	// Optional explicit caps: machine policy max_sessions (unless a policy override lifts
	// it) and machine.throttle directives. 0 means unbounded (load and headroom govern).
	caps := map[string]int{}
	lifts := h.policyLifts(ctx, h.directiveClock())
	for _, w := range open {
		if p := workerPolicy(w); p != nil && p.MaxSessions > 0 && !lifts[w.ID].rules[policy.RuleMaxSessions] {
			caps[w.ID] = p.MaxSessions
		}
	}
	var throttleCaps map[string]int
	f.workers, throttleCaps = h.directives.ApplyMachines(ctx, open)
	for id, tc := range throttleCaps {
		if tc > 0 && (caps[id] <= 0 || tc < caps[id]) {
			caps[id] = tc
		}
	}
	f.dropped = append(f.dropped, droppedBy(open, f.workers, "a directive (pause, drain or throttle)")...)
	f.explicitCap = caps
	f.occupied = h.slotUse(ctx)
	f.holds = h.activeHolds(ctx)
	return f
}

// worker is the fleet's view of machine id (ok false: it takes no new work now).
func (f *placementFleet) worker(id string) (store.Worker, bool) {
	for _, w := range f.workers {
		if w.ID == id {
			return w, true
		}
	}
	return store.Worker{}, false
}

// slotUse counts each machine's actively working sessions, whatever started them. It is
// what an explicit cap (machine policy max_sessions, a throttle) is compared with, and
// the "N active" the fleet views show:
//
//   - its PTY tasks: the heartbeat's active tasks, and the tasks sent to it since;
//   - its chat-backed automatic tasks that have not ended (the Orchestrator's one-shot
//     work, autopilot's issue runs) and the issues leased to it;
//   - the agent chats a person opened, while a turn runs (starting, working or awaiting
//     a decision);
//   - the agent sessions started outside Syre it observes, while running or waiting for
//     input;
//   - any of these whose own turn is over while its sub-agents still run;
//   - the factory domains' work running on it (pipeline runs).
//
// A session idle at its prompt holds nothing, and neither do Orchestrator chats
// (fleet_tools): the control plane never takes a machine's room. (A subscription's run slots
// are a separate count: docs/design/subscriptions.md.)
func (h *Hub) slotUse(ctx context.Context) map[string]int {
	held := h.slotHolders(ctx)
	out := make(map[string]int, len(held))
	for id, s := range held {
		out[id] = len(s)
	}
	return out
}

// slotHolders is slotUse's sessions: per machine, the ids of the tasks and chats counted.
func (h *Hub) slotHolders(ctx context.Context) map[string]map[string]bool {
	held := map[string]map[string]bool{}
	add := func(workerID, taskID string) {
		if workerID == "" || taskID == "" {
			return
		}
		if held[workerID] == nil {
			held[workerID] = map[string]bool{}
		}
		held[workerID][taskID] = true
	}
	h.mu.RLock()
	for id, wc := range h.workers {
		wc.mu.Lock()
		for taskID := range wc.activeTasks {
			add(id, taskID)
		}
		wc.mu.Unlock()
	}
	h.mu.RUnlock()
	if h.store != nil {
		sessions, err := h.store.ListActiveSessionHolders(ctx)
		if err != nil {
			h.logger.Warn("counting active sessions per machine failed", "err", err)
		}
		for workerID, ids := range sessions {
			for _, id := range ids {
				add(workerID, id)
			}
		}
		h.dispatch.slots(ctx, add)
	}
	// A session whose own turn is over while its sub-agents run ("waiting on sub-agents")
	// is still working on its machine.
	for _, a := range h.activityList() {
		if a.WorkerID == "" || !a.HasActiveAgents() {
			continue
		}
		switch {
		case a.TaskID != "":
			if h.store != nil {
				t, err := h.store.GetTask(ctx, a.TaskID)
				if err != nil || protocol.IsTerminalTaskStatus(t.Status) {
					continue
				}
			}
			add(a.WorkerID, a.TaskID)
		case a.ChatID != "":
			if h.store != nil {
				cs, err := h.store.GetChatSession(ctx, a.ChatID)
				if err != nil || cs.FleetTools {
					continue
				}
				if cs.TaskID != "" {
					add(a.WorkerID, cs.TaskID)
					continue
				}
			}
			add(a.WorkerID, a.ChatID)
		}
	}
	return held
}

// gate answers whether the work ask describes may start on machine w (from f) now.
// The checks run in a fixed order and the first refusal is the answer.
func (h *Hub) gate(ctx context.Context, f *placementFleet, w store.Worker, ask placementAsk) gateVerdict {
	occupied := f.occupied[w.ID]
	explicitCap := f.explicitCap[w.ID]
	v := gateVerdict{slots: explicitCap}
	// 1. Holds refuse automatic work on their machine, resource, task or chat.
	if ask.automatic {
		hc := ask.hold
		hc.workerID = w.ID
		hd, held, lift := h.holdVerdictIn(ctx, f.holds, hc)
		if held {
			v.hold, v.reason = &hd, "held"
			if s := strings.TrimSpace(hd.Summary); s != "" {
				v.reason += ": " + s
			}
			return v
		}
		v.holdLift = lift
	}
	// 2. The machine policy: role (a serving machine takes deploys only, and no override
	// changes that), in-use (automatic work), allowed work (the role's defaults unless
	// the policy lists its own), quiet hours, max sessions, load, CPU and RAM reserves.
	vi, lift := h.policyViolation(ctx, w, ask.work, occupied, ask.subject, ask.automatic)
	if vi != nil {
		v.policy, v.reason, v.wait = vi, vi.Message, true
		return v
	}
	v.policyLift = lift
	// 3. Optional explicit operator throttle (from policy max_sessions or machine.throttle).
	if explicitCap > 0 && occupied >= explicitCap {
		v.reason, v.wait = "at configured throttle limit", true
		return v
	}
	if !ask.automatic {
		if v.slots <= 0 {
			v.slots = max(occupied+1, 2)
		}
		return v
	}
	// 4. Admission for automatic work (SYR-YQW8V): Syre Share, shed cooldown,
	// disk/RAM/load hold bands, and launch pacing.
	adm := h.workerAdmission(ctx, w, occupied, ask.reserveMB, explicitCap)
	if v.slots <= 0 {
		v.slots = max(occupied+1, 2)
	}
	if adm.State != fleetapi.AdmissionAccepting {
		v.reason, v.wait = adm.Reason, true
		if v.reason == "" {
			v.reason = "admission state: " + string(adm.State)
		}
		switch {
		case adm.NextAdmitAt != nil:
			v.opensAt = *adm.NextAdmitAt
		case adm.CooldownUntil != nil:
			v.opensAt = *adm.CooldownUntil
		}
	}
	return v
}

// gateRun is one piece of work's placement: the gate for each machine it is offered,
// asked once per machine, and the bookkeeping once it starts.
type gateRun struct {
	h        *Hub
	ctx      context.Context
	fleet    *placementFleet
	ask      placementAsk
	verdicts map[string]gateVerdict
}

func (h *Hub) newGateRun(ctx context.Context, f *placementFleet, ask placementAsk) *gateRun {
	return &gateRun{h: h, ctx: ctx, fleet: f, ask: ask, verdicts: map[string]gateVerdict{}}
}

// check is the gate's verdict for w.
func (g *gateRun) check(w store.Worker) gateVerdict {
	if v, ok := g.verdicts[w.ID]; ok {
		return v
	}
	v := g.h.gate(g.ctx, g.fleet, w, g.ask)
	g.verdicts[w.ID] = v
	return v
}

// admit is check as the scorer asks it (routing.PlacementOpts.Gate): why w is refused
// ("" admits it) and the ceiling its use is weighed against.
func (g *gateRun) admit(w store.Worker) (reason string, slots int) {
	v := g.check(w)
	return v.reason, v.slots
}

// started books the work as started on workerID: the overrides that let it through
// count as used, the launch reserve and pace window take effect at once, and the slot
// is taken for the rest of this snapshot.
func (g *gateRun) started(workerID string) {
	v := g.verdicts[workerID]
	if v.holdLift != nil {
		g.h.useOverride(g.ctx, *v.holdLift)
	}
	if v.policyLift != nil {
		g.h.useOverride(g.ctx, *v.policyLift)
	}
	g.h.admission.recordLaunch(workerID, uint64(max(g.ask.reserveMB, 0)), time.Now())
	if g.fleet.occupied == nil {
		g.fleet.occupied = map[string]int{}
	}
	g.fleet.occupied[workerID]++
}

// waits are the refusals the scheduler looks at again when the machine reports.
func (g *gateRun) waits() []placementWait {
	var out []placementWait
	for id, v := range g.verdicts {
		if v.reason != "" && v.wait {
			out = append(out, placementWait{workerID: id, ask: g.ask, opensAt: v.opensAt})
		}
	}
	return out
}

// placementWait is a machine whose gate refused work a scheduling pass left waiting.
type placementWait struct {
	workerID string
	ask      placementAsk
	// opensAt is when a time-based gate opens (pace window, shed cooldown); zero when the
	// refusal ends on a measurement or on running work ending.
	opensAt time.Time
}

// rescheduleIfAdmitted runs the scheduler when machine w, whose gate refused work the
// last pass left waiting, would now take some of it: a slot freed, a heartbeat measured
// room, its load eased, or a policy window ended.
func (h *Hub) rescheduleIfAdmitted(ctx context.Context, w store.Worker) {
	waits := h.admission.waitingOn(w.ID)
	if len(waits) == 0 {
		return
	}
	f := h.fleetOf(ctx, []store.Worker{w})
	fw, ok := f.worker(w.ID)
	if !ok {
		return
	}
	for _, wt := range waits {
		if h.gate(withDryRun(ctx), &f, fw, wt.ask).reason == "" {
			h.kickScheduler()
			return
		}
	}
}

// machineAdmission is what the gate says about automatic work of unknown size on w
// now, for the fleet views: its slot use, and its admission state (paused, full,
// holding, pacing, cooling down or accepting).
func (h *Hub) machineAdmission(ctx context.Context, w store.Worker) (int, fleetapi.WorkerAdmission) {
	f := h.fleetOf(ctx, []store.Worker{w})
	return h.machineAdmissionIn(ctx, &f, w.ID)
}

// machineAdmissionIn is machineAdmission for machine id of a fleet snapshot already
// taken, so a view of every machine computes the fleet's slot use once.
func (h *Hub) machineAdmissionIn(ctx context.Context, f *placementFleet, id string) (int, fleetapi.WorkerAdmission) {
	occupied := f.occupied[id]
	fw, ok := f.worker(id)
	if !ok {
		return occupied, fleetapi.WorkerAdmission{State: fleetapi.AdmissionPaused, Reason: "takes no new work now"}
	}
	return occupied, h.workerAdmission(ctx, fw, occupied, capacity.UnknownTaskPeakMB, f.explicitCap[id])
}

// waitLog remembers, per waiting task or issue, the refusals last written to the
// placement log, so inspect kind=placement says why it waits without a log row per pass.
type waitLog struct {
	mu   sync.Mutex
	last map[string]string
	// pass is the subjects the current scheduling pass left waiting; endPass forgets
	// the others (placed, canceled or gone).
	pass map[string]bool
}

// beginPass starts a scheduling pass's record of waiting work.
func (l *waitLog) beginPass() {
	l.mu.Lock()
	l.pass = map[string]bool{}
	l.mu.Unlock()
}

// endPass forgets the work the pass did not leave waiting.
func (l *waitLog) endPass() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for subject := range l.last {
		if !l.pass[subject] {
			delete(l.last, subject)
		}
	}
	l.pass = nil
}

// noteWaiting records in the placement log why the scheduler left subject waiting,
// when that changed since the last pass.
func (h *Hub) noteWaiting(ctx context.Context, subject, workKey string, out fleetapi.PlacementOutcome, info placementWorkInfo) {
	reasons := make([]string, 0, len(out.Rejected))
	for _, r := range out.Rejected {
		reasons = append(reasons, r.WorkerID+"="+r.Reason)
	}
	sort.Strings(reasons)
	key := strings.Join(reasons, "\n")
	h.waiting.mu.Lock()
	if h.waiting.last == nil {
		h.waiting.last = map[string]string{}
	}
	same := h.waiting.last[subject] == key
	h.waiting.last[subject] = key
	if h.waiting.pass != nil {
		h.waiting.pass[subject] = true
	}
	h.waiting.mu.Unlock()
	if !same {
		h.logPlacement(ctx, subject, workKey, "scheduler", "", out, info)
	}
}

// notePlaced forgets subject's last refusal: it started.
func (h *Hub) notePlaced(subject string) {
	h.waiting.mu.Lock()
	delete(h.waiting.last, subject)
	h.waiting.mu.Unlock()
}

// rejectionSummary is a short line naming why each machine refused work.
func rejectionSummary(rs []fleetapi.Rejection) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		p := cmp.Or(r.WorkerName, r.WorkerID) + ": " + r.Reason
		if !slices.Contains(parts, p) {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "; ")
}
