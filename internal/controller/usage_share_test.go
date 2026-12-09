package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Usage a chat on one machine saw for a subscription goes to the machine keeping it, as
// a rider; the keeper's own observation, an unknown subscription and an empty reading
// go nowhere.
func TestUsageObservedForwardsToKeeper(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	keeper := cs.connectAgentWorker(t, "w1", "box1", claudeAccount("claude", true))
	other := cs.connectAgentWorker(t, "w2", "box2", claudeAccount("claude", true))
	if k := cs.h.subscriptions.KeeperOf("claude"); k != "w1" {
		t.Fatalf("keeper = %q, want w1", k)
	}

	now := time.Now().UTC()
	usage := []protocol.AgentRateLimit{{Window: "five_hour", UsedPercent: 42, State: "ok", ObservedAt: &now}}
	other.send(protocol.MsgAgentUsageObserved, protocol.AgentUsageShared{AccountID: "claude", Usage: usage, FromWorker: "spoofed"})
	p, err := protocol.DecodePayload[protocol.AgentUsageShared](keeper.expect(protocol.MsgAgentUsageShared, 3*time.Second))
	if err != nil || p.AccountID != "claude" || p.FromWorker != "w2" || len(p.Usage) != 1 || p.Usage[0].UsedPercent != 42 {
		t.Fatalf("shared usage = %+v %v", p, err)
	}

	keeper.send(protocol.MsgAgentUsageObserved, protocol.AgentUsageShared{AccountID: "claude", Usage: usage})
	other.send(protocol.MsgAgentUsageObserved, protocol.AgentUsageShared{AccountID: "nope", Usage: usage})
	other.send(protocol.MsgAgentUsageObserved, protocol.AgentUsageShared{AccountID: "claude"})
	if got := keeper.drain(protocol.MsgAgentUsageShared, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("forwarded %d readings that should go nowhere", len(got))
	}
	if got := other.drain(protocol.MsgAgentUsageShared, 50*time.Millisecond); len(got) != 0 {
		t.Fatal("usage sent to a machine that doesn't keep the subscription")
	}
}
