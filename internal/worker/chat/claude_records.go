package chat

import (
	"encoding/json/jsontext"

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
