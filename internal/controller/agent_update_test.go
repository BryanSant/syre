package controller

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestAgentUpdateMgrClosesOnlyTargetAgentAndReopensOnStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	h := srv.hub

	w := store.Worker{
		ID:     "w-1",
		Name:   "devbox",
		Status: store.WorkerOnline,
		Agents: []string{"claude", "codex"},
	}
	if err := h.store.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	wc := &workerConn{id: w.ID, sendCh: make(chan wsFrame, 8)}
	h.mu.Lock()
	h.workers[w.ID] = wc
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.workers, w.ID)
		h.mu.Unlock()
	}()

	if n := h.agentUpdates.enqueueFleet(ctx, onlyPair(w.ID, protocol.AgentCLIClaude)); n != 1 {
		t.Fatalf("enqueueFleet = %d, want 1", n)
	}
	if h.agentUpdates.closed(w.ID, "claude") {
		t.Fatalf("a waiting update must not close (w-1, claude): it waits for idle time, not a drain")
	}

	// Worker is idle for claude -> advance sends MsgWorkerAgentUpdate immediately.
	h.agentUpdates.advance(ctx)
	select {
	case frame := <-wc.sendCh:
		var env protocol.Envelope
		if err := json.Unmarshal(frame.data, &env); err != nil {
			t.Fatal(err)
		}
		if env.Type != protocol.MsgWorkerAgentUpdate {
			t.Fatalf("msg type = %q, want %q", env.Type, protocol.MsgWorkerAgentUpdate)
		}
	case <-time.After(time.Second):
		t.Fatal("expected MsgWorkerAgentUpdate to be sent to idle worker")
	}
	if !h.agentUpdates.closed(w.ID, "claude") {
		t.Fatalf("expected (w-1, claude) to be closed while its update runs")
	}
	if h.agentUpdates.closed(w.ID, "codex") {
		t.Fatalf("expected (w-1, codex) to remain open while claude updates")
	}
	// schedulingWorkers should strip claude from w-1's available agents, keeping codex.
	sched := h.schedulingWorkers(ctx)
	if len(sched) != 1 || len(sched[0].Agents) != 1 || sched[0].Agents[0] != "codex" {
		t.Fatalf("schedulingWorkers agents = %+v, want only [codex]", sched)
	}

	// Worker reports updated -> reopens placement for claude.
	raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{
		Agent:      "claude",
		State:      protocol.AgentUpdateUpdated,
		OldVersion: "1.0.0",
		NewVersion: "1.1.0",
		Method:     "native",
	})
	h.agentUpdates.onStatus(ctx, wc, protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})

	if h.agentUpdates.closed(w.ID, "claude") {
		t.Fatalf("expected (w-1, claude) to reopen after completion")
	}
	status := h.agentUpdates.Status(ctx)
	var found *AgentUpdateEntry
	for i := range status.Entries {
		if status.Entries[i].Agent == "claude" {
			found = &status.Entries[i]
		}
	}
	if found == nil || found.State != FleetAgentUpdateUpdated || found.Version != "1.1.0" {
		t.Fatalf("unexpected status entry: %+v", found)
	}
}

// TestAgentUpdateMgrWaitsOutABusyMachine: a machine that answers busy (a session or a
// process of the agent runs there) puts the update back to waiting, and the hub asks
// again only after agentUpdateBusyRetry, never sooner and never with a force.
func TestAgentUpdateMgrWaitsOutABusyMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) { c.NoAuth = true })
	h := srv.hub
	now := time.Now().UTC()
	h.agentUpdates.now = func() time.Time { return now }

	w := store.Worker{ID: "w-1", Name: "devbox", Status: store.WorkerOnline, Agents: []string{"claude"}}
	if err := h.store.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	wc := &workerConn{id: w.ID, sendCh: make(chan wsFrame, 8)}
	h.mu.Lock()
	h.workers[w.ID] = wc
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		delete(h.workers, w.ID)
		h.mu.Unlock()
	})
	sent := func() int {
		n := 0
		for {
			select {
			case frame := <-wc.sendCh:
				var env protocol.Envelope
				if err := json.Unmarshal(frame.data, &env); err != nil {
					t.Fatal(err)
				}
				if env.Type == protocol.MsgWorkerAgentUpdate {
					var req map[string]any
					if err := json.Unmarshal(env.Payload, &req); err != nil {
						t.Fatal(err)
					}
					if _, ok := req["force"]; ok {
						t.Fatalf("an update request carries force: %s", env.Payload)
					}
					n++
				}
			default:
				return n
			}
		}
	}

	h.agentUpdates.enqueueFleet(ctx, onlyPair(w.ID, protocol.AgentCLIClaude))
	h.agentUpdates.advance(ctx)
	if n := sent(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
	raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{Agent: "claude", State: protocol.AgentUpdateBusy, Error: "a chat has claude open"})
	h.agentUpdates.onStatus(ctx, wc, protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})
	if h.agentUpdates.closed(w.ID, "claude") {
		t.Fatal("a busy machine must stay open to claude work")
	}
	now = now.Add(agentUpdateBusyRetry - time.Second)
	h.agentUpdates.advance(ctx)
	if n := sent(); n != 0 {
		t.Fatalf("asked again %d time(s) inside the busy retry", n)
	}
	now = now.Add(2 * time.Second)
	h.agentUpdates.advance(ctx)
	if n := sent(); n != 1 {
		t.Fatalf("requests after the busy retry = %d, want 1", n)
	}
}

// TestAgentUpdateMgrRollsOutOneMachineAtATime: an agent's update runs on one machine at
// a time; a failure there doesn't hold the others (updates are never gated).
func TestAgentUpdateMgrRollsOutOneMachineAtATime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) { c.NoAuth = true })
	h := srv.hub
	conns := agentUpdateFleet(t, h, "w-a", "w-b")
	requested := func() []string {
		var out []string
		for id, wc := range conns {
			if len(updateRequests(t, wc)) > 0 {
				out = append(out, id)
			}
		}
		return out
	}
	report := func(id string, st protocol.AgentUpdateState) {
		raw, _ := json.Marshal(protocol.WorkerAgentUpdateStatus{Agent: "claude", State: st, Error: "boom"})
		h.agentUpdates.onStatus(ctx, conns[id], protocol.Envelope{Type: protocol.MsgWorkerAgentUpdateStatus, Payload: raw})
	}

	if n := h.agentUpdates.enqueueFleet(ctx, func(k workerAgentKey) bool { return k.agent == protocol.AgentCLIClaude }); n != 2 {
		t.Fatalf("queued %d, want 2", n)
	}
	h.agentUpdates.advance(ctx)
	first := requested()
	if len(first) != 1 {
		t.Fatalf("requests = %v, want exactly one machine at a time", first)
	}
	report(first[0], protocol.AgentUpdateUpdating)
	h.agentUpdates.advance(ctx)
	if got := requested(); len(got) != 0 {
		t.Fatalf("a second machine was asked while the first ran: %v", got)
	}

	report(first[0], protocol.AgentUpdateFailed)
	h.agentUpdates.advance(ctx)
	if got := requested(); len(got) != 1 || got[0] == first[0] {
		t.Fatalf("after a failure on %s: requests %v, want the other machine", first[0], got)
	}
}

// TestAgentUpdatesAreOnByDefault: an unset setting means on; only a stored false is off.
func TestAgentUpdatesAreOnByDefault(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, _ := newSecurityTestServer(t, nil)
	h := srv.hub
	st := h.agentUpdates.settings(ctx)
	if !st.Enabled {
		t.Fatal("agent CLI updates must be on when the setting was never stored")
	}
	if st.IntervalHours != defaultAgentUpdateIntervalHours || len(st.Pin) != 0 {
		t.Fatalf("defaults = %+v", st)
	}
	if err := h.store.SetSettings(ctx, map[string]string{agentUpdateEnabledSetting: "false"}); err != nil {
		t.Fatal(err)
	}
	if h.agentUpdates.settings(ctx).Enabled {
		t.Fatal(`a stored "false" must turn agent CLI updates off`)
	}
}
