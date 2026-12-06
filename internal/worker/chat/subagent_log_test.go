package chat

import (
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestChatManagerSubagentLogCapturesLiveEvents(t *testing.T) {
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	m := NewManager(ManagerOptions{Now: func() time.Time { return now }})
	c := &chatState{
		id:   "chat-1",
		opts: protocol.AgentChatOpen{ChatID: "chat-1", Agent: "claude", Cwd: "/repo"},
	}
	m.mu.Lock()
	m.chats["chat-1"] = c
	m.mu.Unlock()

	c.mu.Lock()
	m.emitLocked(c, protocol.AgentChatEvent{
		Kind: protocol.EventToolCall,
		ToolCall: &protocol.AgentToolCall{
			ID:    "call-sub",
			Name:  "Agent",
			Input: `{"description":"Run checks","prompt":"Run F4a checks","subagent_type":"general-purpose"}`,
		},
	})
	m.emitLocked(c, protocol.AgentChatEvent{
		Kind:             protocol.EventToolCall,
		ParentToolCallID: "call-sub",
		ToolCall:         &protocol.AgentToolCall{ID: "t1", Name: "Bash", Title: "Run: go test ./...", Status: "running"},
	})
	m.emitLocked(c, protocol.AgentChatEvent{
		Kind:             protocol.EventToolCall,
		ParentToolCallID: "call-sub",
		ToolCall:         &protocol.AgentToolCall{ID: "t1", Name: "Bash", Title: "Run: go test ./...", Status: "completed"},
	})
	m.emitLocked(c, protocol.AgentChatEvent{
		Kind:             protocol.EventMessageDelta,
		ParentToolCallID: "call-sub",
		Text:             "All checks passed.",
	})
	m.emitLocked(c, protocol.AgentChatEvent{
		Kind: protocol.EventJob,
		Job:  &protocol.AgentJob{ToolCallID: "sh-1", TaskID: "b1", OutputFile: "/tmp/claude-1/tasks/b1.output"},
	})
	c.mu.Unlock()

	info := m.ChatJobInfo("chat-1", "call-sub")
	if !info.Found || info.Prompt != "Run F4a checks" || info.AgentType != "general-purpose" {
		t.Fatalf("unexpected subagent meta: %+v", info)
	}
	if len(info.Events) != 2 || info.Events[0].ToolCall.Status != "completed" || info.Events[1].Text != "All checks passed." {
		t.Fatalf("unexpected subagent events: %+v", info.Events)
	}
	shInfo := m.ChatJobInfo("chat-1", "sh-1")
	if shInfo.OutputFile != "/tmp/claude-1/tasks/b1.output" {
		t.Fatalf("unexpected shell output file: %+v", shInfo)
	}
}
