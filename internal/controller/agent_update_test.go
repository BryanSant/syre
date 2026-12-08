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

	if n := h.agentUpdates.enqueueFleet(ctx, w.ID, "claude"); n != 1 {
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

	h.agentUpdates.enqueueFleet(ctx, w.ID, "claude")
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
