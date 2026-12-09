package chat

import (
	"encoding/json/jsontext"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestClaudeToolCallArtifactTitle(t *testing.T) {
	tc := claudeToolCall("tu1", "mcp__claude-artifacts__create_from_type", jsontext.Value(`{"slug":"type-1","title":"Capacity meter — options"}`))
	if tc.Title != "Artifact: Capacity meter — options" {
		t.Fatalf("Title = %q, want %q", tc.Title, "Artifact: Capacity meter — options")
	}
	tc2 := claudeToolCall("tu2", "mcp__claude-artifacts__publish_files", jsontext.Value(`{"slug":"art-1"}`))
	if tc2.Title != "claude-artifacts: publish_files" {
		t.Fatalf("Title = %q, want %q", tc2.Title, "claude-artifacts: publish_files")
	}
}

func TestClaudeToolLinks(t *testing.T) {
	t.Run("create_from_type with mcpMeta and slug in content", func(t *testing.T) {
		content := jsontext.Value(`[{"type":"text","text":"{\"slug\":\"00000000-0000-4000-8000-000000000001\",\"url\":\"https://claude.ai/artifact/Ex4mpleArtifact000001\",\"title\":\"Capacity meter — options\",\"version\":\"1796746615-ec11\"}"}]`)
		meta := jsontext.Value(`{"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"artifacts","version":"0.2.0"}},"url":"https://claude.ai/artifact/Ex4mpleArtifact000001","title":"Capacity meter — options","type":{"url":"https://claude.ai/artifact/Ex4mpleArtifact000002"}}`)

		got := ClaudeToolLinks("mcp__claude-artifacts__create_from_type", content, meta)
		if len(got) != 1 {
			t.Fatalf("len(links) = %d, want 1", len(got))
		}
		want := protocol.AgentLink{
			URL:   "https://claude.ai/artifact/Ex4mpleArtifact000001",
			Title: "Capacity meter — options",
			Kind:  protocol.LinkArtifact,
			ID:    "00000000-0000-4000-8000-000000000001",
		}
		if got[0] != want {
			t.Fatalf("got %+v, want %+v", got[0], want)
		}
	})

	t.Run("publish_files without mcpMeta (stream-json)", func(t *testing.T) {
		content := jsontext.Value(`[{"type":"text","text":"{\"slug\":\"00000000-0000-4000-8000-000000000001\",\"url\":\"https://claude.ai/artifact/Ex4mpleArtifact000001\",\"version\":\"1796746691-0d6f\"}"},{"type":"text","text":"Once this session's watch on this artifact connects..."}]`)

		got := ClaudeToolLinks("mcp__claude-artifacts__publish_files", content, nil)
		if len(got) != 1 {
			t.Fatalf("len(links) = %d, want 1", len(got))
		}
		if got[0].URL != "https://claude.ai/artifact/Ex4mpleArtifact000001" || got[0].ID != "00000000-0000-4000-8000-000000000001" || got[0].Kind != protocol.LinkArtifact {
			t.Fatalf("unexpected link: %+v", got[0])
		}
	})

	t.Run("large un-truncated create_from_type payload keeps url", func(t *testing.T) {
		pad := strings.Repeat("x", ClaudeOutputMax+4096)
		content := jsontext.Value(`[{"type":"text","text":"{\"padding\":\"` + pad + `\",\"slug\":\"s1\",\"url\":\"https://claude.ai/artifact/AbCdEf123\",\"title\":\"Big Design\"}"}]`)

		got := ClaudeToolLinks("mcp__claude-artifacts__create_from_type", content, nil)
		if len(got) != 1 || got[0].URL != "https://claude.ai/artifact/AbCdEf123" || got[0].Title != "Big Design" {
			t.Fatalf("unexpected links: %+v", got)
		}
	})

	t.Run("other MCP server with mcpMeta url gets LinkExternal", func(t *testing.T) {
		meta := jsontext.Value(`{"_meta":{"io.modelcontextprotocol/serverInfo":{"name":"github","version":"1.0.0"}},"url":"https://github.com/org/repo/pull/42","title":"PR #42"}`)

		got := ClaudeToolLinks("mcp__github__create_pr", nil, meta)
		if len(got) != 1 || got[0].Kind != protocol.LinkExternal || got[0].URL != "https://github.com/org/repo/pull/42" {
			t.Fatalf("unexpected links: %+v", got)
		}
	})

	t.Run("unsafe URLs and unrelated tools are ignored", func(t *testing.T) {
		if got := ClaudeToolLinks("mcp__claude-artifacts__publish_files", jsontext.Value(`[{"type":"text","text":"{\"url\":\"javascript:alert(1)\"}"}]`), nil); len(got) != 0 {
			t.Fatalf("expected javascript URL to be rejected, got %+v", got)
		}
		if got := ClaudeToolLinks("Bash", jsontext.Value(`"{\"url\":\"https://example.com\"}"`), nil); len(got) != 0 {
			t.Fatalf("expected non-MCP Bash tool to be ignored, got %+v", got)
		}
	})
}

func TestSessionDocumentLinks(t *testing.T) {
	cases := []struct {
		name, agent, tool, input string
		want                     string // the link's title, "" for none
	}{
		{"a claude plan", "claude", "Write", `{"file_path":"/home/alice/.claude/plans/capacity-meter.md","content":"# Plan"}`, "capacity-meter.md"},
		{"a repo file", "claude", "Write", `{"file_path":"/home/alice/repo/README.md","content":"# Hi"}`, ""},
	}
	for _, c := range cases {
		tc := AddToolLinks(claudeToolCall("tu", c.tool, jsontext.Value(c.input)))
		if c.want == "" {
			if len(tc.Links) != 0 {
				t.Fatalf("%s: got %+v, want no link", c.name, tc.Links)
			}
			continue
		}
		if len(tc.Links) != 1 || tc.Links[0].Kind != protocol.LinkFile || tc.Links[0].Title != c.want {
			t.Fatalf("%s: got %+v", c.name, tc.Links)
		}
	}
	copilot := AddToolLinks(&protocol.AgentToolCall{ID: "c", Name: "edit", Kind: protocol.ToolEdit,
		Paths: []string{"/home/alice/.copilot/session-state/5d1c/plan.md", "/home/alice/repo/plan.md"}})
	if len(copilot.Links) != 1 || copilot.Links[0].Title != "plan.md" || copilot.Links[0].Path != filepath.Clean("/home/alice/.copilot/session-state/5d1c/plan.md") {
		t.Fatalf("copilot plan: %+v", copilot.Links)
	}
}

func TestAgyArtifactLink(t *testing.T) {
	t.Run("write_file with UserFacing ArtifactMetadata", func(t *testing.T) {
		in := jsontext.Value(`{"Path":"/home/alice/.gemini/antigravity-cli/brain/conv-1/implementation_plan.md","ArtifactMetadata":{"UserFacing":true,"Summary":"Plan"}}`)
		link, ok := AgyArtifactLink("write_file", in)
		if !ok || link.Kind != protocol.LinkFile || link.Title != "implementation_plan.md" {
			t.Fatalf("got (%+v, %v)", link, ok)
		}
	})

	t.Run("UserFacing false is skipped", func(t *testing.T) {
		in := jsontext.Value(`{"Path":"/home/alice/.gemini/antigravity-cli/brain/conv-1/internal.md","ArtifactMetadata":{"UserFacing":false}}`)
		if link, ok := AgyArtifactLink("write_file", in); ok {
			t.Fatalf("expected internal artifact to be skipped, got %+v", link)
		}
	})

	t.Run("edit_file directly inside brain/<conv>/ without metadata", func(t *testing.T) {
		in := jsontext.Value(`{"Path":"/home/alice/.gemini/antigravity-cli/brain/conv-1/pitch-deck.md"}`)
		link, ok := AgyArtifactLink("edit_file", in)
		if !ok || link.Kind != protocol.LinkFile || link.Title != "pitch-deck.md" {
			t.Fatalf("got (%+v, %v)", link, ok)
		}
	})

	t.Run("scratch, system_generated, and metadata sidecars are ignored", func(t *testing.T) {
		for _, p := range []string{
			"/home/alice/.gemini/antigravity-cli/brain/conv-1/scratch/notes.md",
			"/home/alice/.gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript.jsonl",
			"/home/alice/.gemini/antigravity-cli/brain/conv-1/pitch-deck.md.metadata.json",
		} {
			if IsAgyBrainArtifactPath(p) {
				t.Fatalf("expected %q to be excluded", p)
			}
		}
	})
}

func TestACPResourceLinks(t *testing.T) {
	raw := jsontext.Value(`[
		{"type":"resource_link","uri":"https://claude.ai/artifact/Ex4mpleArtifact000001","name":"Capacity Meter"},
		{"type":"resource_link","uri":"https://github.com/org/repo/pull/9","name":"PR #9"},
		{"type":"resource_link","uri":"file:///home/alice/.gemini/antigravity-cli/brain/conv-1/plan.md","name":"plan.md"},
		{"type":"resource_link","uri":"file:///tmp/shot.png","mimeType":"image/png","name":"shot.png"}
	]`)
	res := extractToolContent(raw, false)
	if len(res.images) != 1 {
		t.Fatalf("len(images) = %d, want 1", len(res.images))
	}
	if len(res.links) != 3 {
		t.Fatalf("len(links) = %d, want 3: %+v", len(res.links), res.links)
	}
	if res.links[0].Kind != protocol.LinkArtifact || res.links[0].Title != "Capacity Meter" {
		t.Fatalf("link[0] = %+v", res.links[0])
	}
	if res.links[1].Kind != protocol.LinkExternal || res.links[1].Title != "PR #9" {
		t.Fatalf("link[1] = %+v", res.links[1])
	}
	if res.links[2].Kind != protocol.LinkFile || res.links[2].Title != "plan.md" || res.links[2].Path == "" {
		t.Fatalf("link[2] = %+v", res.links[2])
	}
}
