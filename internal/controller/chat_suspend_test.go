package controller

import (
	"context"
	"encoding/json/v2"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func newSuspendTestHub(t *testing.T) (*Hub, context.Context) {
	t.Helper()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) { c.NoAuth = true })
	return srv.hub, userCtx()
}

// A suspend the chat's connected machine cannot be sent leaves the chat as it was,
// rather than recording a suspend the daemon never heard.
func TestSuspendChatUndeliveredLeavesStateAlone(t *testing.T) {
	t.Parallel()
	h, ctx := newSuspendTestHub(t)
	if err := h.store.CreateChatSession(ctx, store.ChatSession{ID: "c-1", Backend: store.ChatBackendAgent, WorkerID: "w-1", Agent: "claude", Status: protocol.ChatStatusWorking}); err != nil {
		t.Fatal(err)
	}
	wc := &workerConn{id: "w-1", sendCh: make(chan wsFrame)} // nobody reads: every send is dropped
	h.mu.Lock()
	h.workers["w-1"] = wc
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.workers, "w-1")
		h.mu.Unlock()
	}()
	if _, err := h.SuspendChat(ctx, "c-1"); err == nil {
		t.Fatal("SuspendChat succeeded though the machine was never told")
	}
	if cs, _ := h.store.GetChatSession(ctx, "c-1"); cs.Status != protocol.ChatStatusWorking || cs.SuspendedBy != "" {
		t.Fatalf("chat after undelivered suspend = %s by %q", cs.Status, cs.SuspendedBy)
	}
}

// Stopping a suspended chat whose machine is offline makes it idle once.
func TestStopOfflineSuspendedChatEmitsIdleOnce(t *testing.T) {
	t.Parallel()
	h, ctx := newSuspendTestHub(t)
	if err := h.store.CreateChatSession(ctx, store.ChatSession{ID: "c-2", Backend: store.ChatBackendAgent, WorkerID: "w-off", Agent: "claude", Status: protocol.ChatStatusSuspended, SuspendedBy: store.SuspendedByUser}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.StopChatWithGrace(ctx, "c-2", 0); err != nil {
		t.Fatal(err)
	}
	evs, err := h.store.ListChatEvents(ctx, "c-2", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	idle := 0
	for _, e := range evs {
		var ev protocol.AgentChatEvent
		if json.Unmarshal([]byte(e.JSON), &ev, protocol.JSONOptions) == nil && ev.Kind == protocol.EventStatus && ev.Status == protocol.ChatStatusIdle {
			idle++
		}
	}
	if idle != 1 {
		t.Fatalf("idle status events = %d, want 1", idle)
	}
}
