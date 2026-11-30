package observe

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestObserveSubagentToolKindThink(t *testing.T) {
	t.Run("cursor Task", func(t *testing.T) {
		tc := cursorToolCall("c1", "Task", jsontext.Value(`{"description":"Check callers","prompt":"Find all callers"}`))
		if tc.Kind != "think" {
			t.Errorf("Kind = %q, want think", tc.Kind)
		}
		if tc.Title != "Agent: Check callers" {
			t.Errorf("Title = %q, want %q", tc.Title, "Agent: Check callers")
		}
	})

	t.Run("codex spawn_agent", func(t *testing.T) {
		tc := codexToolCall("c2", "spawn_agent", `{"task_name":"pong_only","message":"reply pong"}`)
		if tc.Kind != "think" {
			t.Errorf("Kind = %q, want think", tc.Kind)
		}
		if tc.Title != "Agent: pong_only" {
			t.Errorf("Title = %q, want %q", tc.Title, "Agent: pong_only")
		}
	})

	t.Run("agy invoke_subagent", func(t *testing.T) {
		call := pb(1, "c3", 2, "invoke_subagent", 3, `{"Prompt":"Review code","Role":"Code Reviewer","TypeName":"research"}`)
		tc := agyCallFrom(call)
		if tc.Kind != "think" {
			t.Errorf("Kind = %q, want think", tc.Kind)
		}
		if tc.Title != "Agent: Code Reviewer" {
			t.Errorf("Title = %q, want %q", tc.Title, "Agent: Code Reviewer")
		}
	})

	t.Run("copilot task and parentToolCallId", func(t *testing.T) {
		tc := copilotToolCall("c4", "task", "", jsontext.Value(`{"description":"Reply ok","prompt":"Say ok"}`))
		if tc.Kind != "think" {
			t.Errorf("Kind = %q, want think", tc.Kind)
		}
		if tc.Title != "Agent: Reply ok" {
			t.Errorf("Title = %q, want %q", tc.Title, "Agent: Reply ok")
		}
		lines := "" +
			`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:00Z","data":{"toolCallId":"p1","toolName":"task","arguments":{"description":"Run check","prompt":"check"}}}` + "\n" +
			`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:01Z","data":{"toolCallId":"ch1","parentToolCallId":"p1","toolName":"bash","arguments":{"command":"ls"}}}` + "\n" +
			`{"type":"tool.execution_complete","timestamp":"2026-11-30T00:00:02Z","data":{"toolCallId":"ch1","parentToolCallId":"p1","success":true,"result":{"content":"ok"}}}` + "\n"
		evs := CopilotEvents("s1", []byte(lines))
		var childParents []string
		for _, ev := range evs {
			if ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.ID == "ch1" {
				childParents = append(childParents, ev.ParentToolCallID)
			}
		}
		if len(childParents) != 2 || childParents[0] != "p1" || childParents[1] != "p1" {
			t.Errorf("child ParentToolCallIDs = %v, want [p1 p1]", childParents)
		}
	})
}
