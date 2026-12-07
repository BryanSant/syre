package observe

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

func lastToolCall(evs []protocol.AgentChatEvent, id string) *protocol.AgentToolCall {
	var out *protocol.AgentToolCall
	for _, ev := range evs {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.ID == id {
			out = ev.ToolCall
		}
	}
	return out
}

func assertToolExit(t *testing.T, tc *protocol.AgentToolCall, wantStatus protocol.ToolCallStatus, wantCode *int) {
	t.Helper()
	if tc == nil {
		t.Fatalf("missing tool call")
	}
	if tc.Status != wantStatus {
		t.Errorf("Status = %q, want %q", tc.Status, wantStatus)
	}
	if (tc.ExitCode == nil) != (wantCode == nil) || (tc.ExitCode != nil && *tc.ExitCode != *wantCode) {
		t.Errorf("ExitCode = %v, want %v", tc.ExitCode, wantCode)
	}
}

func TestClaudeObservedToolExitCode(t *testing.T) {
	lines := "" +
		`{"type":"assistant","timestamp":"2026-11-30T00:00:00Z","message":{"content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"false"}}]}}` + "\n" +
		`{"type":"user","timestamp":"2026-11-30T00:00:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"Exit code 2\nfailed"}]}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-11-30T00:00:02Z","message":{"content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"echo ok"}}]}}` + "\n" +
		`{"type":"user","timestamp":"2026-11-30T00:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"c2","content":"ok"}]}}` + "\n"
	evs := ClaudeEvents("s1", []byte(lines))
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(2))
	assertToolExit(t, lastToolCall(evs, "c2"), "completed", nil)
}

func TestCodexObservedToolExitCode(t *testing.T) {
	lines := "" +
		// Code-mode exec cell exiting non-zero
		`{"timestamp":"2026-11-30T00:00:00Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c1","name":"exec","input":"await tools.exec_command({cmd:\"false\"})"}}` + "\n" +
		`{"timestamp":"2026-11-30T00:00:01Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_text","text":"Script completed\nWall time 0.1 seconds\nOutput:\n"},{"type":"input_text","text":"{\"chunk_id\":\"a\",\"exit_code\":3,\"output\":\"\"}"}]}}` + "\n" +
		// Unified-exec function_call exiting non-zero
		`{"timestamp":"2026-11-30T00:00:02Z","type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"exec_command","arguments":"{\"cmd\":\"make\"}"}}` + "\n" +
		`{"timestamp":"2026-11-30T00:00:03Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"Chunk ID: 1a\nWall time: 1.0 seconds\nProcess exited with code 2\nOutput:\nmake: fail\n"}}` + "\n" +
		// Legacy shell JSON envelope exiting zero
		`{"timestamp":"2026-11-30T00:00:04Z","type":"response_item","payload":{"type":"function_call","call_id":"c3","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"ls\"]}"}}` + "\n" +
		`{"timestamp":"2026-11-30T00:00:05Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c3","output":"{\"output\":\"a.txt\\n\",\"metadata\":{\"exit_code\":0,\"duration_seconds\":0.1}}"}}` + "\n" +
		// Background exec cell with no exit_code yet
		`{"timestamp":"2026-11-30T00:00:06Z","type":"response_item","payload":{"type":"custom_tool_call","call_id":"c4","name":"exec","input":"await tools.exec_command({cmd:\"sleep 60\"})"}}` + "\n" +
		`{"timestamp":"2026-11-30T00:00:07Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c4","output":"Script completed\nWall time 0.1 seconds\nOutput:\n{\"chunk_id\":\"b\",\"session_id\":42,\"output\":\"\"}"}}` + "\n"

	evs := CodexEvents("s1", []byte(lines))
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(3))
	assertToolExit(t, lastToolCall(evs, "c2"), "failed", new(2))
	assertToolExit(t, lastToolCall(evs, "c3"), "completed", new(0))
	assertToolExit(t, lastToolCall(evs, "c4"), "completed", nil)
}

func TestCursorObservedToolExitCode(t *testing.T) {
	mkMsg := func(role string, parts []cursorPart) cursorMessage {
		b, _ := json.Marshal(parts)
		return cursorMessage{Role: role, Content: jsontext.Value(b)}
	}
	msgs := []cursorMessage{
		mkMsg("assistant", []cursorPart{
			{Type: "tool-call", ToolCallID: "c1", ToolName: "Shell", Args: jsontext.Value(`{"command":"exit 3"}`)},
			{Type: "tool-call", ToolCallID: "c2", ToolName: "Shell", Args: jsontext.Value(`{"command":"echo ok"}`)},
		}),
		mkMsg("tool", []cursorPart{
			{Type: "tool-result", ToolCallID: "c1", ToolName: "Shell", Result: jsontext.Value(`"Exit code: 3\n\nCommand output:\n\n` + "```" + `\nerr\n` + "```" + `"`)},
			{Type: "tool-result", ToolCallID: "c2", ToolName: "Shell", Result: jsontext.Value(`"Exit code: 0\n\nCommand output:\n\n` + "```" + `\nok\n` + "```" + `"`)},
		}),
	}
	evs := CursorEvents("s1", "", msgs, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(3))
	assertToolExit(t, lastToolCall(evs, "c2"), "completed", new(0))
}

func TestCopilotObservedToolExitCode(t *testing.T) {
	lines := "" +
		`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:00Z","data":{"toolCallId":"c1","toolName":"bash","arguments":{"command":"exit 3"}}}` + "\n" +
		`{"type":"tool.execution_complete","timestamp":"2026-11-30T00:00:01Z","data":{"toolCallId":"c1","success":true,"shellExecution":{"exitCode":3},"result":{"content":"\n<shellId: 1 completed with exit code 3>"}}}` + "\n" +
		`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:02Z","data":{"toolCallId":"c2","toolName":"bash","arguments":{"command":"echo ok"}}}` + "\n" +
		`{"type":"tool.execution_complete","timestamp":"2026-11-30T00:00:03Z","data":{"toolCallId":"c2","success":true,"shellExecution":{"exitCode":0},"result":{"content":"ok\n<shellId: 2 completed with exit code 0>"}}}` + "\n" +
		`{"type":"tool.execution_start","timestamp":"2026-11-30T00:00:04Z","data":{"toolCallId":"c3","toolName":"bash","arguments":{"command":"exit 2"}}}` + "\n" +
		`{"type":"tool.execution_complete","timestamp":"2026-11-30T00:00:05Z","data":{"toolCallId":"c3","success":true,"result":{"content":"boom\n<shellId: 3 completed with exit code 2>"}}}` + "\n"

	evs := CopilotEvents("s1", []byte(lines))
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(3))
	assertToolExit(t, lastToolCall(evs, "c2"), "completed", new(0))
	assertToolExit(t, lastToolCall(evs, "c3"), "failed", new(2))
}

func TestAgyObservedToolExitCode(t *testing.T) {
	c1 := agyCall("c1", "run_command", `{"CommandLine":"exit 2","toolSummary":"Fail"}`)
	c2 := agyCall("c2", "run_command", `{"CommandLine":"echo ok","toolSummary":"Pass"}`)
	c3 := agyCall("c3", "run_command", `{"CommandLine":"make","toolSummary":"Truncated fail"}`)
	steps := []agyStep{
		{Idx: 1, Type: 132, Status: agyDone, Payload: agyToolStep(10, c1, "Created At: 2026-11-30T00:00:00Z\nCompleted At: 2026-11-30T00:00:01Z\nCommand exited with code 2.\n\nCommand output:\nboom\r\n")},
		{Idx: 2, Type: 132, Status: agyDone, Payload: agyToolStep(11, c2, "Created At: 2026-11-30T00:00:02Z\nCompleted At: 2026-11-30T00:00:03Z\nCommand exited with code 0.\n\nCommand output:\nok\nCommand exited with code 9.\n")},
		{Idx: 3, Type: 132, Status: agyDone, Payload: agyToolStep(12, c3, "The tool's output was truncated.\n\nHere is a preview:\nCommand exited with code 5.\n\nCommand output:\nfail\n")},
	}
	evs, _ := AgyEvents("s1", steps, 1)
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(2))
	assertToolExit(t, lastToolCall(evs, "c2"), "completed", new(0))
	assertToolExit(t, lastToolCall(evs, "c3"), "failed", new(5))
}

func TestGrokObservedToolExitCode(t *testing.T) {
	lines := "" +
		`{"timestamp":1793746150,"method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","title":"Run false","kind":"execute","status":"in_progress","rawInput":{"variant":"Bash","command":"false"}}}}` + "\n" +
		`{"timestamp":1793746151,"method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"failed"}}],"rawOutput":{"type":"Bash","exit_code":1,"command":"false"}}}}` + "\n" +
		`{"timestamp":1793746152,"method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c2","title":"Run true","kind":"execute","status":"in_progress","rawInput":{"variant":"Bash","command":"true"}}}}` + "\n" +
		`{"timestamp":1793746153,"method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c2","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok"}}],"rawOutput":{"type":"Bash","exit_code":0,"command":"true"}}}}` + "\n"

	evs := GrokEvents("s1", []byte(lines))
	assertToolExit(t, lastToolCall(evs, "c1"), "failed", new(1))
	assertToolExit(t, lastToolCall(evs, "c2"), "completed", new(0))
}
