package chat

// Sub-agents over ACP. An agent that runs a sub-agent (cursor's Task tool) reports it as a
// child session when the client advertises clientCapabilities._meta.subagents:
//
//	subagent_spawned       {subagentSessionId, name, task, _meta.cursor{toolCallId, agentId}}
//	session/update         frames under the child's sessionId (thoughts, messages, tool calls)
//	session/request_permission under the child's sessionId
//	subagent_state_update  {subagentSessionId, state: completed|failed|cancelled|disconnected}
//
// The lifecycle frames arrive on the parent's session (or, for a nested sub-agent, on
// its parent sub-agent's). Every frame is routed by its sessionId: the chat's own
// session's frames make the turn; a known child's become that sub-agent's events (marked
// with ParentToolCallID, the parent's tool call that started it, as claude's sub-agent
// lines are); frames of any other session are dropped, never merged into the turn.

import (
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// acpChild is one running sub-agent session.
type acpChild struct {
	conn       *acpConn // the process it runs in
	toolCall   string   // the parent's tool call that started it
	speaking   bool     // a message of its own is streaming
	background bool     // outlives its tool call (and the turn)
}

// onForeignUpdateLocked handles the session/update frames that are not the chat's own
// turn: sub-agent lifecycle frames, a sub-agent's own frames and frames of an unknown
// session (dropped). It reports false for the chat's own session's other frames. Caller
// holds s.mu.
func (s *acpSession) onForeignUpdateLocked(sid string, u *acpUpdate) ([]protocol.AgentChatEvent, bool) {
	child := s.children[sid]
	own := child == nil && (sid == "" || sid == s.sessionID || s.sessionID == "" || s.connecting)
	switch {
	case u.SessionUpdate == "subagent_spawned" || u.SessionUpdate == "subagent_state_update":
		if !own && child == nil || s.loading {
			return nil, true
		}
		return s.onSubagentFrameLocked(u), true
	case own:
		return nil, false
	case child == nil:
		return nil, true // another session's (an ended sub-agent's late frames)
	}
	t := s.turn
	if t == nil || s.loading {
		return nil, true // a background sub-agent after the turn: not followed
	}
	t.lastEvent = time.Now()
	parent := child.toolCall
	var evs []protocol.AgentChatEvent
	switch u.SessionUpdate {
	case "agent_message_chunk":
		if text := blockText(u.Content); text != "" {
			child.speaking = true
			// Only its live state needs it (the manager keeps it out of the transcript).
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventMessageDelta, TurnID: t.id, ParentToolCallID: parent, Text: text})
		}
	case "agent_thought_chunk":
		if text := blockText(u.Content); text != "" {
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventThoughtDelta, TurnID: t.id, ParentToolCallID: parent, Text: text})
		}
	case "tool_call", "tool_call_update":
		evs = append(evs, child.flush(t.id)...)
		tc := t.toolCall(u)
		cp := *tc
		tc.FullInput, tc.FullInputTruncated = "", false // sent once
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventToolCall, TurnID: t.id, ParentToolCallID: parent, ToolCall: &cp})
		evs = append(evs, s.onParentToolCallLocked(tc, u)...) // a nested sub-agent's Task call
	}
	// Its plan, modes, config and commands are its own, not the chat's.
	return evs, true
}

// flush ends the child's streaming message (back to its own model, as claude's are).
func (c *acpChild) flush(turnID string) []protocol.AgentChatEvent {
	if !c.speaking {
		return nil
	}
	c.speaking = false
	return []protocol.AgentChatEvent{{Kind: protocol.EventMessage, TurnID: turnID, ParentToolCallID: c.toolCall}}
}

// onSubagentFrameLocked applies subagent_spawned / subagent_state_update. Caller holds s.mu.
func (s *acpSession) onSubagentFrameLocked(u *acpUpdate) []protocol.AgentChatEvent {
	id := u.SubagentSessionID
	if id == "" {
		return nil
	}
	turnID := ""
	if s.turn != nil {
		turnID = s.turn.id
		s.turn.lastEvent = time.Now()
	}
	child := s.children[id]
	if u.SessionUpdate == "subagent_state_update" {
		if child == nil {
			return nil
		}
		if acpSubagentEnded(u.State) {
			return s.endChildLocked(id, turnID)
		}
		return []protocol.AgentChatEvent{{Kind: protocol.EventSubagent, TurnID: turnID,
			Subagent: &protocol.AgentSubagent{ID: child.toolCall, Status: protocol.SubagentRunning, Background: child.background}}}
	}
	parent := firstNonEmptyStr(u.subagentToolCallID(), childToolCall(child))
	if parent == "" {
		return nil // can't be attributed: its frames stay unknown and are dropped
	}
	if child == nil {
		if s.children == nil {
			s.children = map[string]*acpChild{}
		}
		child = &acpChild{}
		s.children[id] = child
	}
	child.conn, child.toolCall = s.conn, parent
	return []protocol.AgentChatEvent{{Kind: protocol.EventSubagent, TurnID: turnID, Subagent: &protocol.AgentSubagent{
		ID: parent, Title: s.subagentTitleLocked(parent, u), Status: protocol.SubagentRunning, Background: child.background}}}
}

func childToolCall(c *acpChild) string {
	if c == nil {
		return ""
	}
	return c.toolCall
}

// subagentTitleLocked names a sub-agent: its Task call's title ("Task: Count files" →
// "Count files"), else the start of its task, else its type name.
func (s *acpSession) subagentTitleLocked(toolCall string, u *acpUpdate) string {
	if s.turn != nil {
		if tc := s.turn.tools[toolCall]; tc != nil && tc.Title != "" {
			title, _ := strings.CutPrefix(tc.Title, "Task: ")
			return title
		}
	}
	task, _, _ := strings.Cut(strings.TrimSpace(u.Task), "\n")
	return truncate(firstNonEmptyStr(task, u.Name), 120)
}

// onParentToolCallLocked ends the sub-agents of a tool call that finished, unless the
// call says they go on in the background. Caller holds s.mu.
func (s *acpSession) onParentToolCallLocked(tc *protocol.AgentToolCall, u *acpUpdate) []protocol.AgentChatEvent {
	switch tc.Status {
	case "completed", "failed", "cancelled":
	default:
		return nil
	}
	var out struct {
		IsBackground bool `json:"isBackground"`
	}
	_ = unmarshal(u.RawOutput, &out)
	turnID := ""
	if s.turn != nil {
		turnID = s.turn.id
	}
	var evs []protocol.AgentChatEvent
	for id, c := range s.children {
		if c.toolCall != tc.ID {
			continue
		}
		if out.IsBackground && tc.Status == "completed" {
			if !c.background {
				c.background = true
				evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: turnID,
					Subagent: &protocol.AgentSubagent{ID: c.toolCall, Status: protocol.SubagentRunning, Background: true}})
			}
			continue
		}
		evs = append(evs, s.endChildLocked(id, turnID)...)
	}
	return evs
}

// endChildLocked forgets a sub-agent session and reports it done. Caller holds s.mu.
func (s *acpSession) endChildLocked(id, turnID string) []protocol.AgentChatEvent {
	c := s.children[id]
	if c == nil {
		return nil
	}
	delete(s.children, id)
	evs := c.flush(turnID)
	// Another run of the same Task call (cursor's "<agentId>.N" sessions) keeps it going.
	for _, o := range s.children {
		if o.toolCall == c.toolCall {
			return evs
		}
	}
	return append(evs, protocol.AgentChatEvent{Kind: protocol.EventSubagent, TurnID: turnID,
		Subagent: &protocol.AgentSubagent{ID: c.toolCall, Status: protocol.SubagentDone}})
}

// endChildrenLocked ends the sub-agents that match (turn end, process exit). Caller holds s.mu.
func (s *acpSession) endChildrenLocked(match func(*acpChild) bool) []protocol.AgentChatEvent {
	var evs []protocol.AgentChatEvent
	for id, c := range s.children {
		if match(c) {
			evs = append(evs, s.endChildLocked(id, "")...)
		}
	}
	return evs
}

// acpSubagentEnded reports a subagent_state_update state that ends the sub-agent.
func acpSubagentEnded(state string) bool {
	switch state {
	case "", "running", "in_progress", "pending", "background":
		return false
	}
	return true // completed, failed, cancelled, disconnected
}
