package chat

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestStampActivityTiming(t *testing.T) {
	base := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	c := &chatState{
		turnStartedAt: base,
	}

	// Tool starts at +2s, completes at +7s -> duration 5000ms.
	tStart := base.Add(2 * time.Second)
	evStart := protocol.AgentChatEvent{
		Kind:     protocol.EventToolCall,
		ToolCall: &protocol.AgentToolCall{ID: "tc1", Name: "Bash", Status: protocol.ToolRunning},
	}
	c.stampActivityTimingLocked(&evStart, tStart, tStart)
	if evStart.ToolCall.StartedAt == nil || !evStart.ToolCall.StartedAt.Equal(tStart) {
		t.Fatalf("tool StartedAt = %v, want %v", evStart.ToolCall.StartedAt, tStart)
	}
	if evStart.ToolCall.EndedAt != nil || evStart.ToolCall.DurationMS != nil {
		t.Fatalf("running tool should not have EndedAt/DurationMS: %+v", evStart.ToolCall)
	}

	tEnd := base.Add(7 * time.Second)
	evEnd := protocol.AgentChatEvent{
		Kind:     protocol.EventToolCall,
		ToolCall: &protocol.AgentToolCall{ID: "tc1", Name: "Bash", Status: protocol.ToolCompleted},
	}
	c.stampActivityTimingLocked(&evEnd, tEnd, tEnd)
	if evEnd.ToolCall.StartedAt == nil || !evEnd.ToolCall.StartedAt.Equal(tStart) {
		t.Fatalf("completed tool StartedAt = %v, want %v", evEnd.ToolCall.StartedAt, tStart)
	}
	if evEnd.ToolCall.EndedAt == nil || !evEnd.ToolCall.EndedAt.Equal(tEnd) {
		t.Fatalf("completed tool EndedAt = %v, want %v", evEnd.ToolCall.EndedAt, tEnd)
	}
	if evEnd.ToolCall.DurationMS == nil || *evEnd.ToolCall.DurationMS != 5000 {
		t.Fatalf("completed tool DurationMS = %v, want 5000", evEnd.ToolCall.DurationMS)
	}

	// Elicitation opens at +10s, resolves at +25s -> wait 15000ms.
	eStart := base.Add(10 * time.Second)
	evEl := protocol.AgentChatEvent{
		Kind:        protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{ID: "el1"},
	}
	c.stampActivityTimingLocked(&evEl, eStart, eStart)

	eEnd := base.Add(25 * time.Second)
	evElOK := protocol.AgentChatEvent{
		Kind:        protocol.EventElicitationOK,
		Elicitation: &protocol.AgentElicitation{ID: "el1"},
	}
	c.stampActivityTimingLocked(&evElOK, eEnd, eEnd)
	if evElOK.DurationMS == nil || *evElOK.DurationMS != 15000 {
		t.Fatalf("elicitation DurationMS = %v, want 15000", evElOK.DurationMS)
	}

	// Turn ends at +30s -> total 30000ms, wait 15000ms.
	turnEndAt := base.Add(30 * time.Second)
	evTurnEnd := protocol.AgentChatEvent{
		Kind:       protocol.EventTurnEnd,
		StopReason: protocol.StopEndTurn,
	}
	c.stampActivityTimingLocked(&evTurnEnd, turnEndAt, turnEndAt)
	if evTurnEnd.DurationMS == nil || *evTurnEnd.DurationMS != 30000 {
		t.Fatalf("turn DurationMS = %v, want 30000", evTurnEnd.DurationMS)
	}
	if evTurnEnd.WaitDurationMS == nil || *evTurnEnd.WaitDurationMS != 15000 {
		t.Fatalf("turn WaitDurationMS = %v, want 15000", evTurnEnd.WaitDurationMS)
	}
	if !c.turnStartedAt.IsZero() || c.turnWait != 0 || len(c.toolStarts) != 0 || len(c.elicitStarts) != 0 {
		t.Fatalf("turn timing state was not reset after turn_end")
	}
}
