package agentupdate

import (
	"context"
	"encoding/json/v2"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/fleet/fleettest"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// browsers records the agent_update.status frames the service broadcasts.
type browsers struct {
	mu   sync.Mutex
	last *AgentUpdateFleetStatus
}

func (b *browsers) BroadcastJSON(msgType string, payload any) {
	if msgType != MsgAgentUpdateStatus {
		return
	}
	st := payload.(AgentUpdateFleetStatus)
	b.mu.Lock()
	b.last = &st
	b.mu.Unlock()
}

// take returns the last status broadcast since the previous call (ok false when none).
func (b *browsers) take() (AgentUpdateFleetStatus, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := b.last
	b.last = nil
	if last == nil {
		return AgentUpdateFleetStatus{}, false
	}
	return *last, true
}

// audits records the audit rows the service appends.
type audits struct {
	mu   sync.Mutex
	rows []store.AuditEvent
}

func (a *audits) Record(_ context.Context, e store.AuditEvent) {
	a.mu.Lock()
	a.rows = append(a.rows, e)
	a.mu.Unlock()
}

// pinChange is one OnPinsChanged call.
type pinChange struct {
	worker     string
	prev, next protocol.MachinePolicy
}

// harness is a service over a real store, a fake fleet whose machines are all linked,
// and recording browsers and audit log.
type harness struct {
	s       *Service
	st      *sqlite.SQLiteStore
	fleet   *fleettest.Fleet
	browser *browsers
	audit   *audits
	pinned  []pinChange
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &harness{st: st, fleet: fleettest.New(), browser: &browsers{}, audit: &audits{}}
	h.s = New(Deps{
		Store: st, Links: h.fleet, Browsers: h.browser, Audit: h.audit,
		OnPinsChanged: func(_ context.Context, w store.Worker, prev, next protocol.MachinePolicy) {
			h.pinned = append(h.pinned, pinChange{w.ID, prev, next})
		},
	})
	h.s.Register(h.fleet)
	return h
}

// machines stores linked machines that each run claude, codex and mock.
func (h *harness) machines(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := h.st.UpsertWorker(context.Background(), store.Worker{ID: id, Name: id, Status: store.WorkerOnline, Agents: []string{"claude", "codex", "mock"}}); err != nil {
			t.Fatal(err)
		}
	}
}

// setTools records the agent versions a machine reported in its facts.
func (h *harness) setTools(t *testing.T, id string, tools map[string]string) {
	t.Helper()
	ctx := context.Background()
	w, err := h.st.GetWorker(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(protocol.MachineFacts{Tools: tools})
	w.FactsJSON = string(raw)
	if err := h.st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) setPins(t *testing.T, pins protocol.AgentPins) {
	t.Helper()
	if err := h.s.SetSettings(context.Background(), AgentUpdateSettings{Enabled: true, IntervalHours: 6, Pin: pins}); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) setMachinePins(t *testing.T, id string, pins protocol.AgentPins) {
	t.Helper()
	raw, _ := json.Marshal(protocol.MachinePolicy{AgentUpdatePin: pins}, protocol.JSONOptions)
	if err := h.st.SetWorkerPolicy(context.Background(), id, string(raw)); err != nil {
		t.Fatal(err)
	}
}

// report delivers a machine's update status.
func (h *harness) report(t *testing.T, machine string, st protocol.WorkerAgentUpdateStatus) {
	t.Helper()
	h.fleet.Deliver(t, machine, protocol.MsgWorkerAgentUpdateStatus, st)
}

// requests takes the update requests sent to machine.
func (h *harness) requests(machine string) []protocol.WorkerAgentUpdate {
	var out []protocol.WorkerAgentUpdate
	for _, m := range h.fleet.TakeType(protocol.MsgWorkerAgentUpdate) {
		if m.Machine == machine {
			out = append(out, m.Payload.(protocol.WorkerAgentUpdate))
		}
	}
	return out
}

// requested takes the update requests sent and lists the machines they went to.
func (h *harness) requested() []string {
	var out []string
	for _, m := range h.fleet.TakeType(protocol.MsgWorkerAgentUpdate) {
		out = append(out, m.Machine)
	}
	return out
}

// onlyPair accepts one (machine, agent) pair in enqueueFleet.
func onlyPair(workerID string, agent protocol.AgentCLI) func(workerAgentKey) bool {
	return func(k workerAgentKey) bool { return k.workerID == workerID && k.agent == agent }
}

// queuedPairs lists the (machine/agent) pairs the service has queued or started.
func queuedPairs(s *Service) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, rec := range s.entries {
		switch rec.state {
		case FleetAgentUpdateWaiting, FleetAgentUpdateChecking, FleetAgentUpdateUpdating:
			out = append(out, k.workerID+"/"+string(k.agent))
		case FleetAgentUpdateIdle, FleetAgentUpdateUpdated, FleetAgentUpdateUpToDate, FleetAgentUpdateFailed,
			FleetAgentUpdateUnsupported, FleetAgentUpdateRolledBack, FleetAgentUpdatePinned:
		}
	}
	slices.Sort(out)
	return out
}

// statusOf is the status entry of (workerID, agent).
func statusOf(t *testing.T, st AgentUpdateFleetStatus, workerID string, agent protocol.AgentCLI) AgentUpdateEntry {
	t.Helper()
	for _, e := range st.Entries {
		if e.WorkerID == workerID && e.Agent == agent {
			return e
		}
	}
	t.Fatalf("no status entry for %s/%s in %+v", workerID, agent, st.Entries)
	return AgentUpdateEntry{}
}

// TestClosesOnlyTargetAgentAndReopensOnStatus: a running update closes just its agent on
// its machine, and the machine's report that it finished reopens it.
func TestClosesOnlyTargetAgentAndReopensOnStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	if err := h.st.UpsertWorker(ctx, store.Worker{ID: "w-1", Name: "devbox", Status: store.WorkerOnline, Agents: []string{"claude", "codex"}}); err != nil {
		t.Fatal(err)
	}

	if n := h.s.enqueueFleet(ctx, onlyPair("w-1", protocol.AgentCLIClaude)); n != 1 {
		t.Fatalf("enqueueFleet = %d, want 1", n)
	}
	if h.s.Closed("w-1", "claude") {
		t.Fatalf("a waiting update must not close (w-1, claude): it waits for idle time, not a drain")
	}

	// The machine is idle for claude: advance asks it to update at once.
	h.s.advance(ctx)
	if reqs := h.requests("w-1"); len(reqs) != 1 || reqs[0].Agent != protocol.AgentCLIClaude {
		t.Fatalf("requests = %+v, want claude's update", reqs)
	}
	if !h.s.Closed("w-1", "claude") {
		t.Fatalf("expected (w-1, claude) to be closed while its update runs")
	}
	if h.s.Closed("w-1", "codex") {
		t.Fatalf("expected (w-1, codex) to remain open while claude updates")
	}

	// The machine reports updated: claude reopens.
	h.report(t, "w-1", protocol.WorkerAgentUpdateStatus{
		Agent: "claude", State: protocol.AgentUpdateUpdated, OldVersion: "1.0.0", NewVersion: "1.1.0", Method: "native",
	})
	if h.s.Closed("w-1", "claude") {
		t.Fatalf("expected (w-1, claude) to reopen after completion")
	}
	if e := statusOf(t, h.s.Status(ctx), "w-1", protocol.AgentCLIClaude); e.State != FleetAgentUpdateUpdated || e.Version != "1.1.0" {
		t.Fatalf("unexpected status entry: %+v", e)
	}
}

// TestWaitsOutABusyMachine: a machine that answers busy (a session or a process of the
// agent runs there) puts the update back to waiting, and the service asks again only
// after agentUpdateBusyRetry, never sooner and never with a force.
func TestWaitsOutABusyMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	now := time.Now().UTC()
	h.s.now = func() time.Time { return now }
	if err := h.st.UpsertWorker(ctx, store.Worker{ID: "w-1", Name: "devbox", Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		reqs := h.requests("w-1")
		for _, r := range reqs {
			raw, _ := json.Marshal(r)
			if strings.Contains(string(raw), "force") {
				t.Fatalf("an update request carries force: %s", raw)
			}
		}
		return len(reqs)
	}

	h.s.enqueueFleet(ctx, onlyPair("w-1", protocol.AgentCLIClaude))
	h.s.advance(ctx)
	if n := sent(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
	h.report(t, "w-1", protocol.WorkerAgentUpdateStatus{Agent: "claude", State: protocol.AgentUpdateBusy, Error: "a chat has claude open"})
	if h.s.Closed("w-1", "claude") {
		t.Fatal("a busy machine must stay open to claude work")
	}
	now = now.Add(agentUpdateBusyRetry - time.Second)
	h.s.advance(ctx)
	if n := sent(); n != 0 {
		t.Fatalf("asked again %d time(s) inside the busy retry", n)
	}
	now = now.Add(2 * time.Second)
	h.s.advance(ctx)
	if n := sent(); n != 1 {
		t.Fatalf("requests after the busy retry = %d, want 1", n)
	}
}

// TestRollsOutOneMachineAtATime: an agent's update runs on one machine at a time; a
// failure there doesn't hold the others (updates are never gated).
func TestRollsOutOneMachineAtATime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a", "w-b")
	report := func(id string, st protocol.AgentUpdateState) {
		h.report(t, id, protocol.WorkerAgentUpdateStatus{Agent: "claude", State: st, Error: "boom"})
	}

	if n := h.s.enqueueFleet(ctx, func(k workerAgentKey) bool { return k.agent == protocol.AgentCLIClaude }); n != 2 {
		t.Fatalf("queued %d, want 2", n)
	}
	h.s.advance(ctx)
	first := h.requested()
	if len(first) != 1 {
		t.Fatalf("requests = %v, want exactly one machine at a time", first)
	}
	report(first[0], protocol.AgentUpdateUpdating)
	h.s.advance(ctx)
	if got := h.requested(); len(got) != 0 {
		t.Fatalf("a second machine was asked while the first ran: %v", got)
	}

	report(first[0], protocol.AgentUpdateFailed)
	h.s.advance(ctx)
	if got := h.requested(); len(got) != 1 || got[0] == first[0] {
		t.Fatalf("after a failure on %s: requests %v, want the other machine", first[0], got)
	}
}

// TestASendThatFailsWaitsAgain: an update request the machine's link did not take puts
// the pair back to waiting, held back as after a busy answer.
func TestASendThatFailsWaitsAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a")
	h.fleet.FailSends(fleet.ErrBusy)
	h.s.enqueueFleet(ctx, onlyPair("w-a", protocol.AgentCLIClaude))
	h.s.advance(ctx)
	if h.s.Closed("w-a", "claude") {
		t.Fatal("a request that never reached the machine closes its agent")
	}
	if e := statusOf(t, h.s.Status(ctx), "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdateWaiting || e.Detail != "The machine's send queue was full" {
		t.Fatalf("w-a/claude = %+v, want waiting again", e)
	}
	h.fleet.FailSends(nil)
	h.s.advance(ctx)
	if n := len(h.requests("w-a")); n != 0 {
		t.Fatalf("asked again %d time(s) inside the busy retry", n)
	}
}

// TestUpdatesAreOnByDefault: an unset setting means on; only a stored false is off.
func TestUpdatesAreOnByDefault(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	st := h.s.Settings(ctx)
	if !st.Enabled {
		t.Fatal("agent CLI updates must be on when the setting was never stored")
	}
	if st.IntervalHours != defaultAgentUpdateIntervalHours || len(st.Pin) != 0 {
		t.Fatalf("defaults = %+v", st)
	}
	if err := h.st.SetSettings(ctx, map[string]string{agentUpdateEnabledSetting: "false"}); err != nil {
		t.Fatal(err)
	}
	if h.s.Settings(ctx).Enabled {
		t.Fatal(`a stored "false" must turn agent CLI updates off`)
	}
}

// TestFleetPinHoldsTheInstalledVersion: an agent pinned fleet-wide with no version is
// queued on no machine and shows as pinned.
func TestFleetPinHoldsTheInstalledVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a", "w-b")
	h.setPins(t, protocol.AgentPins{protocol.AgentCLIClaude: ""})

	h.s.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.s); !slices.Equal(got, []string{"w-a/codex", "w-b/codex"}) {
		t.Fatalf("queued %v, want codex only", got)
	}
	st := h.s.Status(ctx)
	for _, id := range []string{"w-a", "w-b"} {
		e := statusOf(t, st, id, protocol.AgentCLIClaude)
		if e.State != FleetAgentUpdatePinned || e.PinScope != AgentPinFleet || e.Detail != "Pinned at the installed version on every machine" {
			t.Fatalf("%s/claude = %+v, want pinned fleet-wide", id, e)
		}
	}
	for _, e := range st.Entries {
		if e.Agent == "mock" {
			t.Fatalf("an agent Syre doesn't update has a status entry: %+v", e)
		}
	}
}

// TestMachinePinOverridesTheFleet: a machine's pin affects only that machine and
// replaces the fleet's pin of the same agent there.
func TestMachinePinOverridesTheFleet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a", "w-b")
	h.setTools(t, "w-a", map[string]string{"claude": "2.1.0", "codex": "0.50.0"})
	h.setPins(t, protocol.AgentPins{protocol.AgentCLICodex: ""})
	h.setMachinePins(t, "w-a", protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.49.0"})

	h.s.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.s); !slices.Equal(got, []string{"w-a/codex", "w-b/claude"}) {
		t.Fatalf("queued %v, want w-a/codex (to its pinned version) and w-b/claude", got)
	}
	st := h.s.Status(ctx)
	if e := statusOf(t, st, "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdatePinned || e.PinScope != AgentPinMachine || !strings.Contains(e.Detail, "on this machine") {
		t.Fatalf("w-a/claude = %+v, want pinned on this machine", e)
	}
	if e := statusOf(t, st, "w-b", protocol.AgentCLICodex); e.State != FleetAgentUpdatePinned || e.PinScope != AgentPinFleet {
		t.Fatalf("w-b/codex = %+v, want pinned fleet-wide", e)
	}
	if e := statusOf(t, st, "w-a", protocol.AgentCLICodex); e.PinScope != AgentPinMachine || e.PinVersion != "0.49.0" {
		t.Fatalf("w-a/codex = %+v, want the machine's pin to 0.49.0", e)
	}

	// The request names the pinned version; codex goes first (agents in order).
	h.s.advance(ctx)
	reqs := h.requests("w-a")
	if len(reqs) != 1 || reqs[0].Agent != protocol.AgentCLICodex || reqs[0].Version != "0.49.0" {
		t.Fatalf("w-a requests = %+v, want codex at 0.49.0", reqs)
	}

	// The machine learns the pins in force there with its directives.
	w, _ := h.st.GetWorker(ctx, "w-a")
	want := protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.49.0"}
	if got := h.s.MachinePins(ctx, w); !maps.Equal(got, want) {
		t.Fatalf("machine pins = %v, want %v", got, want)
	}
}

// TestVersionPinIsSatisfied: an agent pinned to the version it runs is never queued and
// shows as pinned to it.
func TestVersionPinIsSatisfied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a")
	h.setTools(t, "w-a", map[string]string{"claude": "2.1.0"})
	h.setPins(t, protocol.AgentPins{protocol.AgentCLIClaude: "v2.1.0"})

	h.s.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.s); !slices.Equal(got, []string{"w-a/codex"}) {
		t.Fatalf("queued %v, want codex only", got)
	}
	if e := statusOf(t, h.s.Status(ctx), "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdatePinned || e.Detail != "Pinned to v2.1.0 on every machine" {
		t.Fatalf("w-a/claude = %+v", e)
	}
}

// TestPinDropsAWaitingPair: pinning after the pair was queued takes it out of the queue
// before it starts, and the browsers see the pin at once.
func TestPinDropsAWaitingPair(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a")
	// The machine answers busy, so the pair waits in the queue when the pin comes.
	h.s.enqueueFleet(ctx, onlyPair("w-a", protocol.AgentCLIClaude))
	h.s.advance(ctx)
	if n := len(h.requests("w-a")); n != 1 {
		t.Fatalf("%d update requests, want 1", n)
	}
	h.report(t, "w-a", protocol.WorkerAgentUpdateStatus{Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateBusy})
	if got := queuedPairs(h.s); !slices.Equal(got, []string{"w-a/claude"}) {
		t.Fatalf("queued %v, want w-a/claude waiting", got)
	}
	h.browser.take()

	h.setPins(t, protocol.AgentPins{protocol.AgentCLIClaude: ""})
	h.s.PinsChanged(ctx)
	last, ok := h.browser.take()
	if !ok {
		t.Fatal("no agent_update.status broadcast after the pin")
	}
	if e := statusOf(t, last, "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdatePinned {
		t.Fatalf("broadcast w-a/claude = %+v, want pinned", e)
	}
	if v, ok := last.Settings.Pin[protocol.AgentCLIClaude]; !ok || v != "" {
		t.Fatalf("broadcast settings = %+v", last.Settings)
	}

	h.s.now = func() time.Time { return time.Now().Add(2 * agentUpdateBusyRetry) }
	h.s.advance(ctx)
	if got := queuedPairs(h.s); len(got) != 0 {
		t.Fatalf("queued %v after the pin, want none", got)
	}
	if n := len(h.requests("w-a")); n != 0 {
		t.Fatalf("%d update requests reached the machine, want none", n)
	}
}

// TestUnpinQueuesAtOnce: lifting a pin (or changing its version) queues just that pair
// right away; updates are aggressive, not left for the next interval.
func TestUnpinQueuesAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a")
	h.setPins(t, protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: ""})
	h.s.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.s); len(got) != 0 {
		t.Fatalf("queued %v with both pinned", got)
	}
	h.setPins(t, protocol.AgentPins{protocol.AgentCLICodex: ""})
	h.s.PinsChanged(ctx)
	if got := queuedPairs(h.s); !slices.Equal(got, []string{"w-a/claude"}) {
		t.Fatalf("queued %v after unpinning claude, want w-a/claude", got)
	}
}

// TestRollbackPinsTheMachine: a machine that rolled back gets the agent pinned to the
// restored version in its policy (OnPinsChanged hands the change to the hub), the status
// says so, and the rest of the fleet carries on: there's no fleet-wide hold.
func TestRollbackPinsTheMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a", "w-b")

	h.s.enqueueFleet(ctx, func(k workerAgentKey) bool { return k.agent == protocol.AgentCLIClaude })
	h.s.advance(ctx)
	if got := h.requested(); !slices.Equal(got, []string{"w-a"}) {
		t.Fatalf("requests went to %v, want w-a alone (one machine at a time)", got)
	}
	h.browser.take()
	h.report(t, "w-a", protocol.WorkerAgentUpdateStatus{
		Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateRolledBack,
		OldVersion: "2.1.0", NewVersion: "2.2.0", Method: protocol.AgentUpdateNative,
		Error: "failed its health check: --help exited 1",
	})

	w, err := h.st.GetWorker(ctx, "w-a")
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.AgentPins{protocol.AgentCLIClaude: "2.1.0"}
	if pol := machinePolicy(w); pol == nil || !maps.Equal(pol.AgentUpdatePin, want) {
		t.Fatalf("w-a policy = %+v, want claude pinned to 2.1.0", pol)
	}
	if len(h.pinned) != 1 || h.pinned[0].worker != "w-a" || len(h.pinned[0].prev.AgentUpdatePin) != 0 || !maps.Equal(h.pinned[0].next.AgentUpdatePin, want) {
		t.Fatalf("OnPinsChanged calls = %+v, want w-a's policy from no pin to claude's", h.pinned)
	}
	last, ok := h.browser.take()
	if !ok {
		t.Fatal("no live status after the rollback")
	}
	e := statusOf(t, last, "w-a", protocol.AgentCLIClaude)
	if e.State != FleetAgentUpdateRolledBack || e.Version != "2.1.0" || e.PinScope != AgentPinMachine || e.PinVersion != "2.1.0" ||
		!strings.Contains(e.Detail, "Rolled back to 2.1.0") || !strings.Contains(e.Detail, "2.2.0") {
		t.Fatalf("w-a/claude = %+v", e)
	}

	h.s.advance(ctx)
	if reqs := h.requests("w-b"); len(reqs) != 1 || reqs[0].Agent != protocol.AgentCLIClaude {
		t.Fatalf("w-b requests after w-a rolled back = %+v, want claude (no fleet-wide hold)", reqs)
	}
}

// TestReconcileInstallsOncePerConnection: a linked machine is asked once per connection
// for each agent the fleet's active subscriptions need and it lacks; an unlinked one is
// not asked.
func TestReconcileInstallsOncePerConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	for _, sub := range []store.Subscription{
		{ID: store.NewSubscriptionID(), Name: "claude · a", Provider: "claude", AuthType: protocol.SubscriptionAuthAPIKey, Status: protocol.SubscriptionStatusActive, MaxConcurrentSlots: 1},
		{ID: store.NewSubscriptionID(), Name: "muse · off", Provider: "muse", AuthType: protocol.SubscriptionAuthAPIKey, Status: protocol.SubscriptionStatusDisabled, MaxConcurrentSlots: 1},
	} {
		if _, err := h.st.CreateSubscription(ctx, sub); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []store.Worker{
		{ID: "w-a", Name: "alpha", Status: store.WorkerOnline, Agents: []string{"claude"}},
		{ID: "w-b", Name: "beta", Status: store.WorkerOnline, Agents: []string{"grok"}},
		{ID: "w-c", Name: "gamma", Status: store.WorkerOffline, Agents: []string{"grok"}},
	} {
		if err := h.st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	h.fleet.SetOffline("w-c", true)
	installs := func() []fleettest.Sent { return h.fleet.TakeType(protocol.MsgWorkerAgentInstall) }

	h.s.ReconcileFleet(ctx)
	got := installs()
	if len(got) != 1 || got[0].Machine != "w-b" || got[0].Payload.(protocol.WorkerAgentInstall).Agent != protocol.AgentCLIClaude {
		t.Fatalf("installs = %+v, want claude on w-b alone", got)
	}
	if len(h.audit.rows) != 1 || h.audit.rows[0].Action != AuditAgentInstall || h.audit.rows[0].Message != "Auto-install claude on beta" {
		t.Fatalf("audit = %+v", h.audit.rows)
	}
	h.s.ReconcileFleet(ctx)
	if got := installs(); len(got) != 0 {
		t.Fatalf("asked again on the same connection: %+v", got)
	}
	h.s.ForgetInstalls("w-b")
	h.s.ReconcileMachine(ctx, fleet.Machine{ID: "w-b", Name: "beta"}, []string{"grok"})
	if got := installs(); len(got) != 1 || got[0].Machine != "w-b" {
		t.Fatalf("a new connection = %+v, want claude asked for again", got)
	}
}

// TestInstallAgent: the user's install request goes to a linked machine and is audited;
// an agent Syre does not install and a machine that is not linked are refused.
func TestInstallAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t)
	h.machines(t, "w-a")
	if err := h.s.InstallAgent(ctx, "w-a", "cursor"); err == nil {
		t.Fatal("an agent Syre doesn't know was sent to install")
	}
	if err := h.s.InstallAgent(ctx, "w-a", protocol.AgentCLICodex); err != nil {
		t.Fatal(err)
	}
	if got := h.fleet.TakeType(protocol.MsgWorkerAgentInstall); len(got) != 1 || got[0].Payload.(protocol.WorkerAgentInstall).Agent != protocol.AgentCLICodex {
		t.Fatalf("sent %+v", got)
	}
	if len(h.audit.rows) != 1 || h.audit.rows[0].WorkerID != "w-a" || h.audit.rows[0].Message != "Install codex on w-a" {
		t.Fatalf("audit = %+v", h.audit.rows)
	}
	h.fleet.SetOffline("w-a", true)
	if err := h.s.InstallAgent(ctx, "w-a", protocol.AgentCLICodex); err == nil || err.Error() != "w-a is not connected" {
		t.Fatalf("an unlinked machine = %v", err)
	}
}

// TestAgentsReportStoresTheRow: a machine's new agents are stored, and OnAgentsChanged
// gets the row and only the agents it added.
func TestAgentsReportStoresTheRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "syre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := fleettest.New()
	var gotW store.Worker
	var gotAdded []string
	s := New(Deps{Store: st, Links: f, Browsers: &browsers{}, Audit: &audits{},
		OnAgentsChanged: func(_ context.Context, from fleet.Link, w store.Worker, added []string) {
			gotW, gotAdded = w, added
		}})
	s.Register(f)
	if err := st.UpsertWorker(ctx, store.Worker{ID: "w-a", Name: "alpha", Status: store.WorkerOnline, Agents: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	f.Deliver(t, "w-a", protocol.MsgWorkerAgents, protocol.WorkerAgents{Agents: []string{"claude", "codex"}})
	if gotW.ID != "w-a" || !slices.Equal(gotW.Agents, []string{"claude", "codex"}) || !slices.Equal(gotAdded, []string{"codex"}) {
		t.Fatalf("OnAgentsChanged got %+v added %v", gotW, gotAdded)
	}
	if w, err := st.GetWorker(ctx, "w-a"); err != nil || !slices.Equal(w.Agents, []string{"claude", "codex"}) {
		t.Fatalf("stored agents %v (%v)", w.Agents, err)
	}
}
