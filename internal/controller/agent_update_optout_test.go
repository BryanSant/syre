package controller

import (
	"context"
	"encoding/json/v2"
	"io"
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

// queuedPairs lists the (machine/agent) pairs the hub has queued or started.
func queuedPairs(m *agentUpdateMgr) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k, rec := range m.entries {
		if rec.state == FleetAgentUpdateWaiting || rec.state == FleetAgentUpdateUpdating {
			out = append(out, k.workerID+"/"+string(k.agent))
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

// TestAgentUpdateFleetOptOutIsNeverQueued: an agent opted out fleet-wide is queued on no
// machine, by the scheduled check or an explicit apply, and shows as opted_out.
func TestAgentUpdateFleetOptOutIsNeverQueued(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	agentUpdateFleet(t, h, "w-a", "w-b")
	if err := h.agentUpdates.setSettings(ctx, AgentUpdateSettings{Enabled: true, IntervalHours: 6, OptOut: []protocol.AgentCLI{protocol.AgentCLIClaude}}); err != nil {
		t.Fatal(err)
	}

	h.agentUpdates.enqueueFleet(ctx, "", "", false)
	h.agentUpdates.enqueueFleet(ctx, "", "claude", true)
	if got, want := queuedPairs(h.agentUpdates), []string{"w-a/codex", "w-b/codex"}; !slices.Equal(got, want) {
		t.Fatalf("queued %v, want %v (claude is opted out, mock is never updated)", got, want)
	}
	st := h.agentUpdates.Status(ctx)
	for _, id := range []string{"w-a", "w-b"} {
		e := statusOf(t, st, id, protocol.AgentCLIClaude)
		if e.State != FleetAgentUpdateOptedOut || !strings.Contains(e.Detail, "off for claude") {
			t.Fatalf("%s/claude = %+v, want opted_out", id, e)
		}
		if e := statusOf(t, st, id, protocol.AgentCLICodex); e.State != FleetAgentUpdateWaiting {
			t.Fatalf("%s/codex = %+v, want waiting", id, e)
		}
	}
	for _, e := range st.Entries {
		if e.Agent == "mock" {
			t.Fatalf("mock is not an agent Syre updates: %+v", e)
		}
	}
}

// TestAgentUpdateMachineOptOutIsNeverQueued: an agent opted out in one machine's policy
// is not queued there, and the other machines still update it.
func TestAgentUpdateMachineOptOutIsNeverQueued(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	agentUpdateFleet(t, h, "w-a", "w-b")
	raw, _ := json.Marshal(protocol.MachinePolicy{AgentUpdateOptOut: []protocol.AgentCLI{protocol.AgentCLIClaude}}, protocol.JSONOptions)
	if err := h.store.SetWorkerPolicy(ctx, "w-a", string(raw)); err != nil {
		t.Fatal(err)
	}

	h.agentUpdates.enqueueFleet(ctx, "", "", true)
	if got, want := queuedPairs(h.agentUpdates), []string{"w-a/codex", "w-b/claude", "w-b/codex"}; !slices.Equal(got, want) {
		t.Fatalf("queued %v, want %v", got, want)
	}
	st := h.agentUpdates.Status(ctx)
	if e := statusOf(t, st, "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdateOptedOut || !strings.Contains(e.Detail, "on this machine") {
		t.Fatalf("w-a/claude = %+v, want opted_out on this machine", e)
	}
	if e := statusOf(t, st, "w-b", protocol.AgentCLIClaude); e.State != FleetAgentUpdateWaiting {
		t.Fatalf("w-b/claude = %+v: another machine's opt-out must not affect it", e)
	}
}

// TestAgentUpdateOptOutDropsAWaitingPair: opting out after the pair was queued takes it
// out of the queue before it starts, and the browsers get opted_out at once.
func TestAgentUpdateOptOutDropsAWaitingPair(t *testing.T) {
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	conns := agentUpdateFleet(t, h, "w-a")
	c := &browserClient{cancel: func() {}, ctx: ctx, sendCh: make(chan wsFrame, 64), subs: map[string]bool{}, chatSubs: map[string]bool{}}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	})
	// The machine answers busy, so the pair waits in the queue when the opt-out comes.
	h.agentUpdates.enqueueFleet(ctx, "w-a", "claude", true)
	h.agentUpdates.advance(ctx)
	if n := len(conns["w-a"].sendCh); n != 1 {
		t.Fatalf("%d update requests, want 1", n)
	}
	<-conns["w-a"].sendCh
	raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{Agent: protocol.AgentCLIClaude, State: protocol.AgentUpdateBusy})
	h.agentUpdates.onStatus(ctx, conns["w-a"], protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})
	if got := queuedPairs(h.agentUpdates); !slices.Equal(got, []string{"w-a/claude"}) {
		t.Fatalf("queued %v, want w-a/claude waiting", got)
	}
	for len(c.sendCh) > 0 {
		<-c.sendCh
	}

	if err := h.agentUpdates.setSettings(ctx, AgentUpdateSettings{Enabled: true, IntervalHours: 6, OptOut: []protocol.AgentCLI{protocol.AgentCLIClaude}}); err != nil {
		t.Fatal(err)
	}
	h.agentUpdates.optOutChanged(ctx)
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
		if err := json.Unmarshal(env.Payload, &last); err != nil {
			t.Fatal(err)
		}
		got = true
	}
	if !got {
		t.Fatal("no agent_update.status broadcast after the opt-out")
	}
	if e := statusOf(t, last, "w-a", protocol.AgentCLIClaude); e.State != FleetAgentUpdateOptedOut {
		t.Fatalf("broadcast w-a/claude = %+v, want opted_out", e)
	}
	if !slices.Equal(last.Settings.OptOut, []protocol.AgentCLI{protocol.AgentCLIClaude}) {
		t.Fatalf("broadcast settings = %+v", last.Settings)
	}

	h.agentUpdates.now = func() time.Time { return time.Now().Add(2 * agentUpdateBusyRetry) }
	h.agentUpdates.advance(ctx)
	if got := queuedPairs(h.agentUpdates); len(got) != 0 {
		t.Fatalf("queued %v after the opt-out, want none", got)
	}
	if n := len(conns["w-a"].sendCh); n != 0 {
		t.Fatalf("%d messages reached the machine, want none", n)
	}
}

// TestAgentUpdateSettingsAPIRoundTrips: PUT /api/agent-updates/settings stores the
// switch, interval and opt-out, GET reads them back, and an unknown agent is refused.
// The machine opt-out round-trips through PUT /api/workers/{id}/policy.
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

	code, body := call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":false,"interval_hours":12,"opt_out":["codex","claude","codex"]}`)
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
	want := AgentUpdateSettings{Enabled: false, IntervalHours: 12, OptOut: []protocol.AgentCLI{protocol.AgentCLIClaude, protocol.AgentCLICodex}}
	if st.Settings.Enabled != want.Enabled || st.Settings.IntervalHours != want.IntervalHours || !slices.Equal(st.Settings.OptOut, want.OptOut) {
		t.Fatalf("settings = %+v, want %+v", st.Settings, want)
	}
	if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"opt_out":["mock"]}`); code != http.StatusBadRequest {
		t.Fatalf("PUT an unknown agent = %d %s, want 400", code, body)
	}
	if code, body = call(http.MethodPut, "/api/agent-updates/settings", `{"enabled":true,"interval_hours":6,"opt_out":[]}`); code != http.StatusOK || !strings.Contains(body, `"opt_out":[]`) {
		t.Fatalf("clearing the opt-out = %d %s", code, body)
	}

	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_opt_out":["pi"]}`); code != http.StatusOK {
		t.Fatalf("PUT policy = %d %s", code, body)
	}
	code, body = call(http.MethodGet, "/api/workers/w-a/policy", "")
	if code != http.StatusOK || !strings.Contains(body, `"agent_update_opt_out":["pi"]`) {
		t.Fatalf("GET policy = %d %s", code, body)
	}
	if code, body = call(http.MethodPut, "/api/workers/w-a/policy", `{"agent_update_opt_out":["shell"]}`); code != http.StatusBadRequest {
		t.Fatalf("PUT policy with an unknown agent = %d %s, want 400", code, body)
	}
	if w, err := srv.store.GetWorker(ctx, "w-a"); err != nil || !strings.Contains(w.PolicyJSON, `"pi"`) {
		t.Fatalf("a refused policy must leave the stored one: %q %v", w.PolicyJSON, err)
	}
}
