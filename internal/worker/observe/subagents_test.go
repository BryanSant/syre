package observe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestClaudeSubagentReader(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "sess1.jsonl")
	subDir := filepath.Join(dir, "sess1", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subLines := strings.Join([]string{
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"Check F4a tests"},"timestamp":"2026-12-06T14:00:00Z"}`,
		`{"type":"assistant","isSidechain":true,"message":{"id":"m1","content":[{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"go test ./internal/worker/check/..."}}]},"timestamp":"2026-12-06T14:00:02Z"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(subDir, "agent-a7.jsonl"), []byte(subLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "agent-a7.meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"ta"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	job := protocol.ActivityNode{ID: "ta", ToolCallID: "ta", AgentTaskID: "a7", Kind: protocol.NodeSubagent, Background: true}
	snap := PollSubagent(context.Background(), "claude", sessionPath, "sess1", job, 0)
	if !snap.Found || !snap.HasOutput || snap.State != protocol.ActivityWorking || !strings.Contains(snap.Label, "go test") || snap.AgentType != "general-purpose" {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	// Unchanged version skips re-reading.
	snap2 := PollSubagent(context.Background(), "claude", sessionPath, "sess1", job, snap.Version)
	if !snap2.Found || snap2.State != "" {
		t.Fatalf("expected unchanged skip, got %+v", snap2)
	}
	detail := ReadSubagent(context.Background(), "claude", sessionPath, "sess1", job)
	if !detail.Available || detail.Prompt != "Check F4a tests" || detail.AgentType != "general-purpose" || len(detail.Events) != 1 || detail.Events[0].ToolCall.Name != "Bash" {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	// Marking finished in .meta.json ends a background sub-agent.
	if err := os.WriteFile(filepath.Join(subDir, "agent-a7.meta.json"), []byte(`{"agentType":"general-purpose","toolUseId":"ta","finished":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	snap3 := PollSubagent(context.Background(), "claude", sessionPath, "sess1", job, snap.Version)
	if !snap3.Finished || snap3.Status != protocol.JobDone {
		t.Fatalf("expected finished snap, got %+v", snap3)
	}
}

func TestCodexSubagentReader(t *testing.T) {
	root := t.TempDir()
	dayDir := filepath.Join(root, "sessions", "2026", "12", "06")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentPath := filepath.Join(dayDir, "rollout-2026-12-06T14-00-00-00000000-0000-0000-0000-000000000001.jsonl")
	childID := "00000000-0000-0000-0000-000000000002"
	childPath := filepath.Join(dayDir, "rollout-2026-12-06T14-00-01-"+childID+".jsonl")
	childLines := strings.Join([]string{
		`{"timestamp":"2026-12-06T14:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Inspect parser"}]}}}`,
		`{"timestamp":"2026-12-06T14:00:02Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}","call_id":"c1"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(childPath, []byte(childLines), 0o644); err != nil {
		t.Fatal(err)
	}

	job := protocol.ActivityNode{ID: "sp1", ToolCallID: "sp1", AgentTaskID: childID, Kind: protocol.NodeSubagent, Background: true}
	snap := PollSubagent(context.Background(), "codex", parentPath, "00000000-0000-0000-0000-000000000001", job, 0)
	if !snap.Found || !snap.HasOutput || snap.State != protocol.ActivityWorking || !strings.Contains(snap.Label, "go test") {
		t.Fatalf("unexpected codex snap: %+v", snap)
	}
	detail := ReadSubagent(context.Background(), "codex", parentPath, "00000000-0000-0000-0000-000000000001", job)
	if !detail.Available || detail.Prompt != "Inspect parser" || len(detail.Events) != 1 {
		t.Fatalf("unexpected codex detail: %+v", detail)
	}
}

func TestCopilotSubagentReader(t *testing.T) {
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "events.jsonl")
	lines := strings.Join([]string{
		`{"type":"user.message","id":"u1","timestamp":"2026-12-06T14:00:00Z","agentId":"ag-1","data":{"content":"Check lint rules"}}`,
		`{"type":"tool.execution_start","id":"t1","timestamp":"2026-12-06T14:00:01Z","agentId":"ag-1","data":{"toolCallId":"tc1","parentToolCallId":"call_sub","toolName":"bash","arguments":{"command":"make lint"}}}`,
		`{"type":"user.message","id":"u2","timestamp":"2026-12-06T14:00:01Z","agentId":"ag-other","data":{"content":"Unrelated sub-agent"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(eventsPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	job := protocol.ActivityNode{ID: "call_sub", ToolCallID: "call_sub", AgentTaskID: "ag-1", Kind: protocol.NodeSubagent, AgentType: "explore"}
	snap := PollSubagent(context.Background(), "copilot", eventsPath, "sess1", job, 0)
	if !snap.Found || !snap.HasOutput || snap.State != protocol.ActivityWorking || !strings.Contains(snap.Label, "make lint") {
		t.Fatalf("unexpected copilot snap: %+v", snap)
	}
	detail := ReadSubagent(context.Background(), "copilot", eventsPath, "sess1", job)
	if !detail.Available || detail.Prompt != "Check lint rules" || len(detail.Events) != 1 || detail.Events[0].ToolCall.ID != "tc1" {
		t.Fatalf("unexpected copilot detail: %+v", detail)
	}
}
