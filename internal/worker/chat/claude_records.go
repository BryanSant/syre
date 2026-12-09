package chat

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// The helpers below turn claude's message content into the normalized events, for the
// observed-session source that reads claude's own transcripts (internal/worker/observe):
// those records carry the same content blocks as the stream-json the engine reads.

// ClaudeInputMax and ClaudeOutputMax bound a tool card's input and output text.
const (
	ClaudeInputMax  = claudeInputMax
	ClaudeOutputMax = claudeOutputMax
)

// ClaudeToolCall is the tool card for a tool_use block (status left empty).
func ClaudeToolCall(id, name string, input jsontext.Value) *protocol.AgentToolCall {
	return claudeToolCall(id, name, input)
}

// ClaudePlan is the plan a TodoWrite input sets (nil when it carries none).
func ClaudePlan(input jsontext.Value) []protocol.AgentPlanItem { return claudePlan(input) }

// ClaudeToolResultText flattens a tool_result content (a string or content blocks).
func ClaudeToolResultText(raw jsontext.Value) string { return claudeToolResultText(raw) }

// ClaudeToolResult extracts text and path-based image references from a tool_result.
func ClaudeToolResult(raw jsontext.Value, paths []string) (string, []protocol.AgentImage) {
	return claudeToolResult(raw, paths, "", false)
}

// ClaudeExitCode extracts a Bash tool_result's leading "Exit code N", if present.
func ClaudeExitCode(text string) (int, bool) { return claudeToolExitCode(text) }

// Redact removes token-looking strings from s.
func Redact(s string) string { return ccRedact(s, nil) }

// Truncate shortens s to at most max bytes on a rune boundary, marking the cut.
func Truncate(s string, max int) string { return ccTruncate(s, max) }

// ClaudeAgentResult is what claude's structured result of an Agent (Task) tool call says
// about the agent it started: the transcript record's toolUseResult, a stream-json user
// line's tool_use_result.
type ClaudeAgentResult struct {
	AgentID     string `json:"agentId"`
	IsAsync     bool   `json:"isAsync"`
	Status      string `json:"status"`
	Description string `json:"description"`
}

// claudeAgentAsyncLaunched is ClaudeAgentResult.Status for an agent launched to run on.
const claudeAgentAsyncLaunched = "async_launched"

// Async reports whether the call only launched the agent, which runs on in the
// background until its task notification. claude does that for a run_in_background call
// and, on its own, for others too, so the call's input does not tell: its result does.
func (r ClaudeAgentResult) Async() bool {
	return r.IsAsync || r.Status == claudeAgentAsyncLaunched
}

// ClaudeToolLinks extracts external resource links (such as claude.ai artifacts) from a
// Claude tool_result's raw content and/or the record's top-level mcpMeta. It runs on the
// un-truncated payload so large responses (e.g. create_from_type) never lose their URL.
func ClaudeToolLinks(toolName string, content, mcpMeta jsontext.Value) []protocol.AgentLink {
	isArtifactTool := strings.HasPrefix(toolName, "mcp__claude-artifacts__")
	if !isArtifactTool && len(mcpMeta) == 0 {
		return nil
	}

	var rawURL, title, id string
	isArtifact := isArtifactTool

	if len(mcpMeta) > 0 {
		var meta struct {
			URL   string `json:"url"`
			Title string `json:"title"`
			Meta  struct {
				ServerInfo struct {
					Name string `json:"name"`
				} `json:"io.modelcontextprotocol/serverInfo"`
			} `json:"_meta"`
		}
		if json.Unmarshal(mcpMeta, &meta) == nil {
			rawURL = strings.TrimSpace(meta.URL)
			title = strings.TrimSpace(meta.Title)
			if meta.Meta.ServerInfo.Name == "artifacts" {
				isArtifact = true
			}
		}
	}

	if isArtifact {
		for _, text := range claudeResultTextBlocks(content) {
			var payload struct {
				URL   string `json:"url"`
				Title string `json:"title"`
				Slug  string `json:"slug"`
			}
			if json.Unmarshal([]byte(text), &payload) != nil {
				continue
			}
			if rawURL == "" {
				rawURL = strings.TrimSpace(payload.URL)
			}
			if title == "" {
				title = strings.TrimSpace(payload.Title)
			}
			if id == "" {
				id = strings.TrimSpace(payload.Slug)
			}
			if rawURL != "" && id != "" {
				break
			}
		}
	}

	if !isSafeHTTPURL(rawURL) {
		return nil
	}
	kind := protocol.LinkExternal
	if isArtifact || isClaudeArtifactURL(rawURL) {
		kind = protocol.LinkArtifact
	}
	if id == "" {
		id = rawURL
	}
	return []protocol.AgentLink{{
		URL:   rawURL,
		Title: ccTruncate(title, 200),
		Kind:  kind,
		ID:    id,
	}}
}

func claudeResultTextBlocks(raw jsontext.Value) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			out = append(out, b.Text)
		}
	}
	return out
}

func isSafeHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http"
}

func isClaudeArtifactURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return (host == "claude.ai" || strings.HasSuffix(host, ".claude.ai")) && strings.HasPrefix(u.Path, "/artifact/")
}
