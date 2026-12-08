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

	if n := h.agentUpdates.enqueueFleet(ctx, w.ID, "claude", false); n != 1 {
		t.Fatalf("enqueueFleet = %d, want 1", n)
	}
	if !h.agentUpdates.closed(w.ID, "claude") {
		t.Fatalf("expected (w-1, claude) to be closed while waiting")
	}
	if h.agentUpdates.closed(w.ID, "codex") {
		t.Fatalf("expected (w-1, codex) to remain open while claude updates")
	}

	// schedulingWorkers should strip claude from w-1's available agents, keeping codex.
	sched := h.schedulingWorkers(ctx)
	if len(sched) != 1 || len(sched[0].Agents) != 1 || sched[0].Agents[0] != "codex" {
		t.Fatalf("schedulingWorkers agents = %+v, want only [codex]", sched)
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
