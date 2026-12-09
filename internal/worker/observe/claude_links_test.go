package observe

import (
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/chat"
)

func TestClaudeEventsArtifactLinks(t *testing.T) {
	pad := strings.Repeat("a", chat.ClaudeOutputMax+1024)
	lines := strings.Join([]string{
		`{"type":"assistant","timestamp":"2026-12-08T16:16:54Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"mcp__claude-artifacts__create_from_type","input":{"slug":"type-1","title":"Capacity meter — options"}}]}}`,
		`{"type":"user","timestamp":"2026-12-08T16:16:56Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":[{"type":"text","text":"{\"padding\":\"` + pad + `\",\"slug\":\"00000000-0000-4000-8000-000000000001\",\"url\":\"https://claude.ai/artifact/Ex4mpleArtifact000001\",\"title\":\"Capacity meter — options\"}"}]}]},"mcpMeta":{"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"artifacts","version":"0.2.0"}},"url":"https://claude.ai/artifact/Ex4mpleArtifact000001","title":"Capacity meter — options"}}`,
		`{"type":"assistant","timestamp":"2026-12-08T16:18:08Z","message":{"id":"m2","role":"assistant","content":[{"type":"tool_use","id":"tu2","name":"mcp__claude-artifacts__publish_files","input":{"slug":"00000000-0000-4000-8000-000000000001"}}]}}`,
		`{"type":"user","timestamp":"2026-12-08T16:18:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":[{"type":"text","text":"{\"slug\":\"00000000-0000-4000-8000-000000000001\",\"url\":\"https://claude.ai/artifact/Ex4mpleArtifact000001\",\"version\":\"2\"}"}]}]},"mcpMeta":{"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"artifacts","version":"0.2.0"}},"url":"https://claude.ai/artifact/Ex4mpleArtifact000001"}}`,
	}, "\n")

	evs := ClaudeEvents("sess-1", []byte(lines))
	var completed []*protocol.AgentToolCall
	for _, ev := range evs {
		if ev.Kind == protocol.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Status == protocol.ToolCompleted {
			completed = append(completed, ev.ToolCall)
		}
	}
	if len(completed) != 2 {
		t.Fatalf("got %d completed tool calls, want 2", len(completed))
	}
	for i, tc := range completed {
		if len(tc.Links) != 1 {
			t.Fatalf("call %d (%s): len(Links) = %d, want 1", i, tc.ID, len(tc.Links))
		}
		if tc.Links[0].URL != "https://claude.ai/artifact/Ex4mpleArtifact000001" {
			t.Fatalf("call %d URL = %q", i, tc.Links[0].URL)
		}
		if tc.Links[0].ID != "00000000-0000-4000-8000-000000000001" {
			t.Fatalf("call %d ID = %q", i, tc.Links[0].ID)
		}
		if tc.Links[0].Kind != protocol.LinkArtifact {
			t.Fatalf("call %d Kind = %q, want %q", i, tc.Links[0].Kind, protocol.LinkArtifact)
		}
	}
	if completed[0].Links[0].Title != "Capacity meter — options" {
		t.Fatalf("call 0 Title = %q", completed[0].Links[0].Title)
	}
}

func TestAgyCallFromArtifactLink(t *testing.T) {
	args := `{"Path":"/home/alice/.gemini/antigravity-cli/brain/conv-1/implementation_plan.md","ArtifactMetadata":{"UserFacing":true,"Summary":"Plan"}}`
	call := pb(1, "call-1", 2, "write_file", 3, args)
	tc := agyCallFrom(call)
	if len(tc.Links) != 1 {
		t.Fatalf("len(Links) = %d, want 1", len(tc.Links))
	}
	if tc.Links[0].Kind != protocol.LinkFile || tc.Links[0].Title != "implementation_plan.md" {
		t.Fatalf("unexpected link: %+v", tc.Links[0])
	}
}
