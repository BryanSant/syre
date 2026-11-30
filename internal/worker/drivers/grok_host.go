package drivers

import (
	"os"
	"path/filepath"
	"strings"
)

// grok 2.0 (the unified channel) runs a Cursor agent host and writes no updates.jsonl
// (SYR-4MJPC). A task's session (still the --session-id the driver chose, honoured by
// --single and the TUI) leaves:
//
//   - <grokHome>/agent-host/projects/<slug>/agent-transcripts/<id>/<id>.jsonl, appended
//     as the session runs: {"role":"user"|"assistant","message":{"content":[{"type":"text",
//     "text"},{"type":"tool_use","name","input"}]}} per line;
//   - <grokHome>/agent-host/sessions/<id>/usage.json: the session's running totals
//     (turnCount, modelUsage per model), rewritten after each turn.
//
// Tool calls become milestones, assistant text the summary, and each new turn in
// usage.json a "Turn completed" milestone with that turn's tokens (the totals' growth).

// findHostTranscript locates a grok 2.0 session's agent transcript ("" if not yet).
func findHostTranscript(grokHome, sessionID string) string {
	if grokHome == "" || sessionID == "" {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(grokHome, "agent-host", "projects", "*", "agent-transcripts", sessionID, sessionID+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// grokHostLine is one agent transcript line.
type grokHostLine struct {
	Role    string `json:"role"`
	Message struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

// grokHostToolKind is the ACP kind grokToolEvent knows for a grok 2.0 (Cursor) tool.
func grokHostToolKind(name string) string {
	switch name {
	case "Shell":
		return "execute"
	case "Read":
		return "read"
	case "Write":
		return "write"
	case "StrReplace", "Edit", "MultiEdit", "ApplyPatch", "Delete":
		return "edit"
	case "Grep", "Glob", "SemanticSearch":
		return "search"
	case "AskQuestion":
		return "ask_user"
	}
	return ""
}

func (d *GrokDriver) parseHostLine(t *grokTask, raw []byte, emit func(TelemetryEvent)) {
	var l grokHostLine
	if unmarshal(raw, &l) != nil || l.Role != "assistant" {
		return
	}
	for _, c := range l.Message.Content {
		switch c.Type {
		case "text":
			if s := strings.TrimSpace(c.Text); s != "" {
				d.mu.Lock()
				t.lastMessage = s
				d.mu.Unlock()
			}
		case "tool_use":
			u := grokUpdate{Title: c.Name, Kind: grokHostToolKind(c.Name), RawInput: c.Input}
			u.Meta.Tool.Name = c.Name
			emit(grokToolEvent(u))
		}
	}
}

// grokHostUsage is a grok 2.0 session's usage.json.
type grokHostUsage struct {
	Session struct {
		TurnCount  int `json:"turnCount"`
		ModelUsage map[string]struct {
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
			CachedReadTokens int64 `json:"cachedReadTokens"`
			CostUsdTicks     int64 `json:"costUsdTicks"`
		} `json:"modelUsage"`
	} `json:"session"`
}

// pollHostUsage reports the turns usage.json gained since the last poll: their tokens
// per model and a "Turn completed" milestone (plus waiting_input in the TUI).
func (d *GrokDriver) pollHostUsage(t *grokTask, emit func(TelemetryEvent)) {
	path := filepath.Join(t.grokHome, "agent-host", "sessions", t.sessionID, "usage.json")
	info, err := os.Stat(path)
	if err != nil || info.ModTime().Equal(t.usageMod) {
		return
	}
	raw, err := os.ReadFile(path)
	var u grokHostUsage
	if err != nil || unmarshal(raw, &u) != nil {
		return // mid-rewrite: next poll
	}
	t.usageMod = info.ModTime()
	if u.Session.TurnCount <= t.turns {
		return
	}
	t.turns = u.Session.TurnCount
	if t.usage == nil {
		t.usage = map[string][4]int64{}
	}
	for model, m := range u.Session.ModelUsage {
		prev := t.usage[model]
		cur := [4]int64{m.InputTokens, m.OutputTokens, m.CachedReadTokens, m.CostUsdTicks}
		t.usage[model] = cur
		if in, out := cur[0]-prev[0], cur[1]-prev[1]; in > 0 || out > 0 {
			emit(grokUsageEvent(model, in, out, max(0, cur[2]-prev[2]), max(0, cur[3]-prev[3])))
		}
	}
	emit(TelemetryEvent{Kind: "milestone", Message: "Turn completed", Meta: map[string]any{"stop_reason": "end_turn"}})
	if t.interactive {
		emit(TelemetryEvent{Kind: "waiting_input", Message: "grok is waiting for your next prompt"})
	}
}
