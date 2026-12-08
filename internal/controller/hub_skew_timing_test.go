package controller

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestNormalizeWorkerEventTimes(t *testing.T) {
	hubNow := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	// Worker clock is 2 minutes fast relative to hub.
	skew := 2 * time.Minute
	wc := &workerConn{id: "w1", name: "worker-1"}
	wc.skew.Observe(hubNow.Add(skew), hubNow)

	wStart := hubNow.Add(skew).Add(-10 * time.Second)
	wEnd := hubNow.Add(skew)
	dur := int64(10000)
	wait := int64(3000)

	ev := protocol.AgentChatEvent{
		Kind:           protocol.EventToolCall,
		At:             wEnd,
		EndedAt:        &wEnd,
		DurationMS:     &dur,
		WaitDurationMS: &wait,
		ToolCall: &protocol.AgentToolCall{
			ID:         "tc1",
			Name:       "Bash",
			Status:     protocol.ToolCompleted,
			StartedAt:  &wStart,
			EndedAt:    &wEnd,
			DurationMS: &dur,
		},
	}

	got := normalizeWorkerEventTimes(ev, wc)
	wantStart := hubNow.Add(-10 * time.Second)
	if !got.At.Equal(hubNow) {
		t.Fatalf("At = %v, want %v", got.At, hubNow)
	}
	if got.EndedAt == nil || !got.EndedAt.Equal(hubNow) {
		t.Fatalf("EndedAt = %v, want %v", got.EndedAt, hubNow)
	}
	if got.ToolCall.StartedAt == nil || !got.ToolCall.StartedAt.Equal(wantStart) {
		t.Fatalf("ToolCall.StartedAt = %v, want %v", got.ToolCall.StartedAt, wantStart)
	}
	if got.ToolCall.EndedAt == nil || !got.ToolCall.EndedAt.Equal(hubNow) {
		t.Fatalf("ToolCall.EndedAt = %v, want %v", got.ToolCall.EndedAt, hubNow)
	}
	if got.DurationMS == nil || *got.DurationMS != dur || got.WaitDurationMS == nil || *got.WaitDurationMS != wait {
		t.Fatalf("monotonic durations should not change: dur=%v wait=%v", got.DurationMS, got.WaitDurationMS)
	}
	if got.ToolCall.DurationMS == nil || *got.ToolCall.DurationMS != dur {
		t.Fatalf("ToolCall.DurationMS should not change: %v", got.ToolCall.DurationMS)
	}
}
