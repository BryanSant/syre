package controller

import (
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// agentUpdateFleet registers connected machines that each run claude and codex, and
// returns their connections by id.
func agentUpdateFleet(t *testing.T, h *Hub, ids ...string) map[string]*workerConn {
	t.Helper()
	ctx := context.Background()
	conns := map[string]*workerConn{}
	for _, id := range ids {
		if err := h.store.UpsertWorker(ctx, store.Worker{ID: id, Name: id, Status: store.WorkerOnline, Agents: []string{"claude", "codex", "mock"}}); err != nil {
			t.Fatal(err)
		}
		conns[id] = &workerConn{id: id, sendCh: make(chan wsFrame, 16)}
	}
	h.mu.Lock()
	for id, wc := range conns {
		h.workers[id] = wc
	}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		for id := range conns {
			delete(h.workers, id)
		}
		h.mu.Unlock()
	})
	return conns
}

// setTools records the agent versions a machine reported in its facts.
func setTools(t *testing.T, h *Hub, id string, tools map[string]string) {
	t.Helper()
	ctx := context.Background()
	w, err := h.store.GetWorker(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(protocol.MachineFacts{Tools: tools})
	w.FactsJSON = string(raw)
	if err := h.store.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
}

// onlyPair accepts one (machine, agent) pair in enqueueFleet.
func onlyPair(workerID string, agent protocol.AgentCLI) func(workerAgentKey) bool {
	return func(k workerAgentKey) bool { return k.workerID == workerID && k.agent == agent }
}

// queuedPairs lists the (machine/agent) pairs the hub has queued or started.
func queuedPairs(m *agentUpdateMgr) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k, rec := range m.entries {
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

// updateRequests drains the update requests a machine was sent.
func updateRequests(t *testing.T, wc *workerConn) []protocol.WorkerAgentUpdate {
	t.Helper()
	var out []protocol.WorkerAgentUpdate
	for len(wc.sendCh) > 0 {
		frame := <-wc.sendCh
		var env protocol.Envelope
		if err := json.Unmarshal(frame.data, &env); err != nil {
			t.Fatal(err)
		}
		if env.Type != protocol.MsgWorkerAgentUpdate {
			continue
		}
		req, err := protocol.DecodePayload[protocol.WorkerAgentUpdate](env)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, req)
	}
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

// browserTap registers a browser connection and returns the last agent_update.status it
// received since the previous call (ok false when none).
func browserTap(t *testing.T, h *Hub) func() (AgentUpdateFleetStatus, bool) {
	t.Helper()
	c := &browserClient{cancel: func() {}, ctx: context.Background(), sendCh: make(chan wsFrame, 256), subs: map[string]bool{}, chatSubs: map[string]bool{}}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	})
	return func() (AgentUpdateFleetStatus, bool) {
		var last AgentUpdateFleetStatus
		got := false
		for len(c.sendCh) > 0 {
			frame := <-c.sendCh
			var env protocol.Envelope
			if err := json.Unmarshal(frame.data, &env); err != nil {
				t.Fatal(err)
			}
			if env.Type != MsgAgentUpdateStatus {
				continue
			}
			last = AgentUpdateFleetStatus{}
			if err := json.Unmarshal(env.Payload, &last); err != nil {
				t.Fatal(err)
			}
			got = true
		}
		return last, got
	}
}

func setPins(t *testing.T, h *Hub, pins protocol.AgentPins) {
	t.Helper()
	if err := h.agentUpdates.setSettings(context.Background(), AgentUpdateSettings{Enabled: true, IntervalHours: 6, Pin: pins}); err != nil {
		t.Fatal(err)
	}
}

func setMachinePins(t *testing.T, h *Hub, id string, pins protocol.AgentPins) {
	t.Helper()
	raw, _ := json.Marshal(protocol.MachinePolicy{AgentUpdatePin: pins}, protocol.JSONOptions)
	if err := h.store.SetWorkerPolicy(context.Background(), id, string(raw)); err != nil {
		t.Fatal(err)
	}
}

// TestAgentUpdateFleetPinHoldsTheInstalledVersion: an agent pinned fleet-wide with no
// version is queued on no machine and shows as pinned.
func TestAgentUpdateFleetPinHoldsTheInstalledVersion(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	agentUpdateFleet(t, h, "w-a", "w-b")
	setPins(t, h, protocol.AgentPins{protocol.AgentCLIClaude: ""})

	h.agentUpdates.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/codex", "w-b/codex"}) {
		t.Fatalf("queued %v, want codex only", got)
	}
	st := h.agentUpdates.Status(ctx)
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

// TestAgentUpdateMachinePinOverridesTheFleet: a machine's pin affects only that machine
// and replaces the fleet's pin of the same agent there.
func TestAgentUpdateMachinePinOverridesTheFleet(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	conns := agentUpdateFleet(t, h, "w-a", "w-b")
	setTools(t, h, "w-a", map[string]string{"claude": "2.1.0", "codex": "0.50.0"})
	setPins(t, h, protocol.AgentPins{protocol.AgentCLICodex: ""})
	setMachinePins(t, h, "w-a", protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.49.0"})

	h.agentUpdates.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/codex", "w-b/claude"}) {
		t.Fatalf("queued %v, want w-a/codex (to its pinned version) and w-b/claude", got)
	}
	st := h.agentUpdates.Status(ctx)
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
	h.agentUpdates.advance(ctx)
	reqs := updateRequests(t, conns["w-a"])
	if len(reqs) != 1 || reqs[0].Agent != protocol.AgentCLICodex || reqs[0].Version != "0.49.0" {
		t.Fatalf("w-a requests = %+v, want codex at 0.49.0", reqs)
	}

	// The machine learns the pins in force there with its directives.
	w, _ := h.store.GetWorker(ctx, "w-a")
	want := protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.49.0"}
	if got := h.agentUpdates.machinePins(ctx, w); !maps.Equal(got, want) {
		t.Fatalf("machine pins = %v, want %v", got, want)
	}
}

// TestAgentUpdateVersionPinIsSatisfied: an agent pinned to the version it runs is never
// queued and shows as pinned to it.
func TestAgentUpdateVersionPinIsSatisfied(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	agentUpdateFleet(t, h, "w-a")
	setTools(t, h, "w-a", map[string]string{"claude": "2.1.0"})
	setPins(t, h, protocol.AgentPins{protocol.AgentCLIClaude: "v2.1.0"})

	h.agentUpdates.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/codex"}) {
		t.Fatalf("queued %v, want codex only", got)
	}
	if e := statusOf(t, h.agentUpdates.Status(ctx), "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdatePinned || e.Detail != "Pinned to v2.1.0 on every machine" {
		t.Fatalf("w-a/claude = %+v", e)
	}
}

// TestAgentUpdatePinDropsAWaitingPair: pinning after the pair was queued takes it out of
// the queue before it starts, and the browsers see the pin at once.
func TestAgentUpdatePinDropsAWaitingPair(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	conns := agentUpdateFleet(t, h, "w-a")
	tap := browserTap(t, h)
	// The machine answers busy, so the pair waits in the queue when the pin comes.
	h.agentUpdates.enqueueFleet(ctx, onlyPair("w-a", protocol.AgentCLIClaude))
	h.agentUpdates.advance(ctx)
	if n := len(updateRequests(t, conns["w-a"])); n != 1 {
		t.Fatalf("%d update requests, want 1", n)
	}
	raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateBusy})
	h.agentUpdates.onStatus(ctx, conns["w-a"], protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/claude"}) {
		t.Fatalf("queued %v, want w-a/claude waiting", got)
	}
	tap()

	setPins(t, h, protocol.AgentPins{protocol.AgentCLIClaude: ""})
	h.agentUpdates.pinsChanged(ctx)
	last, ok := tap()
	if !ok {
		t.Fatal("no agent_update.status broadcast after the pin")
	}
	if e := statusOf(t, last, "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdatePinned {
		t.Fatalf("broadcast w-a/claude = %+v, want pinned", e)
	}
	if v, ok := last.Settings.Pin[protocol.AgentCLIClaude]; !ok || v != "" {
		t.Fatalf("broadcast settings = %+v", last.Settings)
	}

	h.agentUpdates.now = func() time.Time { return time.Now().Add(2 * agentUpdateBusyRetry) }
	h.agentUpdates.advance(ctx)
	if got := queuedPairs(h.agentUpdates); len(got) != 0 {
		t.Fatalf("queued %v after the pin, want none", got)
	}
	if n := len(updateRequests(t, conns["w-a"])); n != 0 {
		t.Fatalf("%d update requests reached the machine, want none", n)
	}
}

// TestAgentUpdateUnpinQueuesAtOnce: lifting a pin (or changing its version) queues just
// that pair right away; updates are aggressive, not left for the next interval.
func TestAgentUpdateUnpinQueuesAtOnce(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	agentUpdateFleet(t, h, "w-a")
	setPins(t, h, protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: ""})
	h.agentUpdates.enqueueFleet(ctx, nil)
	if got := queuedPairs(h.agentUpdates); len(got) != 0 {
		t.Fatalf("queued %v with both pinned", got)
	}
	setPins(t, h, protocol.AgentPins{protocol.AgentCLICodex: ""})
	h.agentUpdates.pinsChanged(ctx)
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/claude"}) {
		t.Fatalf("queued %v after unpinning claude, want w-a/claude", got)
	}
}

// TestAgentUpdateRollbackPinsTheMachine: a machine that rolled back gets the agent
// pinned to the restored version in its policy (pushed to it with its directives), the
// status says so, and the rest of the fleet carries on: there's no fleet-wide hold.
func TestAgentUpdateRollbackPinsTheMachine(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	conns := agentUpdateFleet(t, h, "w-a", "w-b")
	tap := browserTap(t, h)

	h.agentUpdates.enqueueFleet(ctx, func(k workerAgentKey) bool { return k.agent == protocol.AgentCLIClaude })
	h.agentUpdates.advance(ctx)
	if n := len(updateRequests(t, conns["w-a"])); n != 1 {
		t.Fatalf("w-a requests = %d, want 1 (one machine at a time)", n)
	}
	if n := len(updateRequests(t, conns["w-b"])); n != 0 {
		t.Fatalf("w-b was asked while w-a ran: %d", n)
	}
	raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{
		Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateRolledBack,
		OldVersion: "2.1.0", NewVersion: "2.2.0", Method: protocol.AgentUpdateNative,
		Error: "failed its health check: --help exited 1",
	})
	h.agentUpdates.onStatus(ctx, conns["w-a"], protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})

	w, err := h.store.GetWorker(ctx, "w-a")
	if err != nil {
		t.Fatal(err)
	}
	pol := workerPolicy(w)
	if pol == nil || !maps.Equal(pol.AgentUpdatePin, protocol.AgentPins{protocol.AgentCLIClaude: "2.1.0"}) {
		t.Fatalf("w-a policy = %+v, want claude pinned to 2.1.0", pol)
	}
	var pushed *protocol.WorkerDirectivesPayload
	for len(conns["w-a"].sendCh) > 0 {
		frame := <-conns["w-a"].sendCh
		var env protocol.Envelope
		if err := json.Unmarshal(frame.data, &env); err != nil {
			t.Fatal(err)
		}
		if env.Type == protocol.MsgWorkerDirectives {
			p, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](env)
			if err != nil {
				t.Fatal(err)
			}
			pushed = &p
		}
	}
	if pushed == nil || pushed.AgentPins[protocol.AgentCLIClaude] != "2.1.0" {
		t.Fatalf("directives pushed to w-a = %+v, want claude's pin", pushed)
	}
	last, ok := tap()
	if !ok {
		t.Fatal("no live status after the rollback")
	}
	e := statusOf(t, last, "w-a", protocol.AgentCLIClaude)
	if e.State != FleetAgentUpdateRolledBack || e.Version != "2.1.0" || e.PinScope != AgentPinMachine || e.PinVersion != "2.1.0" ||
		!strings.Contains(e.Detail, "Rolled back to 2.1.0") || !strings.Contains(e.Detail, "2.2.0") {
		t.Fatalf("w-a/claude = %+v", e)
	}

	h.agentUpdates.advance(ctx)
	if reqs := updateRequests(t, conns["w-b"]); len(reqs) != 1 || reqs[0].Agent != protocol.AgentCLIClaude {
		t.Fatalf("w-b requests after w-a rolled back = %+v, want claude (no fleet-wide hold)", reqs)
	}
}

// TestAgentUpdateSettingsAPIRoundTrips: PUT /api/agent-updates/settings stores the
// switch, interval and pins, GET reads them back, and an unknown agent or a version that
// isn't one is refused. The machine pins round-trip through PUT /api/workers/{id}/policy.
func TestAgentUpdateSettingsAPIRoundTrips(t *testing.T) {
	ctx := context.Background()
	srv, ts := newSecurityTestServer(t, nil)
	agentUpdateFleet(t, srv.hub, "w-a")
	hdr := map[string]string{"Content-Type": "application/json", "X-Syre-Request": "1"}
	call := func(method, path, body string) (int, string) {
		resp := doReq(t, method, ts.URL+path, strings.NewReader(body), hdr)
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	code, body := call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":false,"interval_hours":12,"pin":{"codex":"0.50.0","claude":""}}`)
	if code != http.StatusOK {
		t.Fatalf("PUT settings = %d %s", code, body)
	}
	code, body = call(http.MethodGet, "/api/agent-updates", "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, body)
	}
	var st AgentUpdateFleetStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	wantPins := protocol.AgentPins{protocol.AgentCLIClaude: "", protocol.AgentCLICodex: "0.50.0"}
	if st.Settings.Enabled || st.Settings.IntervalHours != 12 || !maps.Equal(st.Settings.Pin, wantPins) {
		t.Fatalf("settings = %+v", st.Settings)
	}
	for _, bad := range []string{`{"mock":""}`, `{"claude":"1.0; rm -rf ~"}`, `{"claude":"latest"}`} {
		if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"pin":`+bad+`}`); code != http.StatusBadRequest {
			t.Fatalf("PUT pin %s = %d %s, want 400", bad, code, body)
		}
	}
	if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"pin":{}}`); code != http.StatusOK || !strings.Contains(body, `"pin":{}`) {
		t.Fatalf("clearing the pins = %d %s", code, body)
	}
	if code, _ = call(http.MethodPost, "/api/agent-updates/apply", ""); code == http.StatusAccepted {
		t.Fatal("POST /api/agent-updates/apply still exists: updates are automatic")
	}

	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_pin":{"pi":"0.80.1"}}`); code != http.StatusOK {
		t.Fatalf("PUT policy = %d %s", code, body)
	}
	code, body = call(http.MethodGet, "/api/workers/w-a/policy", "")
	if code != http.StatusOK || !strings.Contains(body, `"agent_update_pin":{"pi":"0.80.1"}`) {
		t.Fatalf("GET policy = %d %s", code, body)
	}
	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_pin":{"shell":""}}`); code != http.StatusBadRequest {
		t.Fatalf("PUT policy with an unknown agent = %d %s, want 400", code, body)
	}
	if w, err := srv.store.GetWorker(ctx, "w-a"); err != nil || !strings.Contains(w.PolicyJSON, `"pi"`) {
		t.Fatalf("a refused policy must leave the stored one: %q %v", w.PolicyJSON, err)
	}
}
