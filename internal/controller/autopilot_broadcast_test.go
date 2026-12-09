package controller

import (
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// A burst of issue updates sends browsers one autopilot snapshot, not one per update.
func TestAutopilotBroadcastsCoalesce(t *testing.T) {
	th := newTestHub(t)
	h := th.h
	c := &browserClient{cancel: func() {}, ctx: context.Background(), sendCh: make(chan wsFrame, 256), subs: map[string]bool{}, chatSubs: map[string]bool{}}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	t.Cleanup(func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
	})
	for range 10 {
		h.broadcastAutopilotUpdate(context.Background())
	}
	frames := 0
	drain := func() {
		for len(c.sendCh) > 0 {
			frame := <-c.sendCh
			var env protocol.Envelope
			if err := json.Unmarshal(frame.data, &env); err != nil {
				t.Fatal(err)
			}
			var p protocol.FleetUpdatePayload
			if env.Type == protocol.MsgFleetUpdate && json.Unmarshal(env.Payload, &p) == nil && p.Kind == protocol.FleetKindAutopilot {
				frames++
			}
		}
	}
	waitFor(t, 10*time.Second, "the coalesced autopilot snapshot", func() bool { drain(); return frames > 0 })
	// A second window would have been armed by the time the first fired, so it would
	// fire within one more delay (a real timer: no clock seam to drive it).
	h.autopilot.mu.Lock()
	pending := h.autopilot.broadcastDue
	h.autopilot.mu.Unlock()
	if pending {
		t.Fatal("a second autopilot broadcast is pending")
	}
	time.Sleep(autopilotBroadcastDelay)
	drain()
	if frames != 1 {
		t.Fatalf("autopilot frames = %d, want 1", frames)
	}
}
