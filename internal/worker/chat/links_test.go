package chat

import (
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestToolLinksAnyAgent(t *testing.T) {
	t.Parallel()
	const reply = `{"slug":"slug-1","url":"https://claude.ai/artifact/Ex4mple","title":"Capacity meter","version":"v3"}`
	cases := []struct {
		name, tool string
		kind       protocol.ToolCallKind
		text       string
		wantURL    string
		wantID     string
		wantTitle  string
	}{
		{name: "codex server.tool", tool: "claude-artifacts.publish_version", kind: protocol.ToolOther, text: reply,
			wantURL: "https://claude.ai/artifact/Ex4mple", wantID: "slug-1", wantTitle: "Capacity meter"},
		{name: "acp title", tool: "publish_version claude-artifacts: publish_version", kind: protocol.ToolOther, text: reply,
			wantURL: "https://claude.ai/artifact/Ex4mple", wantID: "slug-1", wantTitle: "Capacity meter"},
		{name: "server under another name", tool: "pages.publish", kind: protocol.ToolOther, text: reply,
			wantURL: "https://claude.ai/artifact/Ex4mple", wantID: "slug-1", wantTitle: "Capacity meter"},
		{name: "artifacts tool, url in prose", tool: "mcp__claude_artifacts__edit_version", kind: protocol.ToolOther,
			text: "Published: https://claude.ai/artifact/AbC-9_x?v=2.", wantURL: "https://claude.ai/artifact/AbC-9_x?v=2", wantID: "AbC-9_x"},
		{name: "a read that mentions one", tool: "Read", kind: protocol.ToolRead, text: reply},
		{name: "a shell command that prints one", tool: "Bash", kind: protocol.ToolExecute, text: "https://claude.ai/artifact/Ex4mple"},
		{name: "another MCP tool's prose", tool: "notes.search", kind: protocol.ToolOther, text: "see https://claude.ai/artifact/Ex4mple"},
		{name: "another MCP tool's non-artifact url", tool: "notes.create", kind: protocol.ToolOther, text: `{"url":"https://example.com/x"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := ToolLinks(c.tool, c.kind, c.text)
			if c.wantURL == "" {
				if len(got) != 0 {
					t.Fatalf("got %+v, want none", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("got %+v, want one link", got)
			}
			l := got[0]
			if l.URL != c.wantURL || l.ID != c.wantID || l.Title != c.wantTitle || l.Kind != protocol.LinkArtifact {
				t.Fatalf("got %+v", l)
			}
		})
	}
}

func TestAddToolLinksCopiesOnlyWhenItAdds(t *testing.T) {
	t.Parallel()
	plain := &protocol.AgentToolCall{ID: "1", Name: "Bash", Kind: protocol.ToolExecute, Output: "ok"}
	if AddToolLinks(plain) != plain {
		t.Fatal("a call with no artifact was copied")
	}
	failed := &protocol.AgentToolCall{ID: "2", Name: "claude-artifacts.publish_version", Kind: protocol.ToolOther,
		Status: protocol.ToolFailed, Output: `{"url":"https://claude.ai/artifact/X"}`}
	if AddToolLinks(failed) != failed {
		t.Fatal("a failed call got links")
	}
	held := &protocol.AgentToolCall{ID: "3", Name: "claude-artifacts.publish_version", Kind: protocol.ToolOther,
		Output: `{"url":"https://claude.ai/artifact/X","title":"T"}`}
	got := AddToolLinks(held)
	if got == held || len(held.Links) != 0 {
		t.Fatal("the driver's call was written to")
	}
	if len(got.Links) != 1 || got.Links[0].ID != "X" {
		t.Fatalf("links %+v", got.Links)
	}
	if again := AddToolLinks(got); again != got {
		t.Fatal("a call whose links are already there was copied again")
	}
}
