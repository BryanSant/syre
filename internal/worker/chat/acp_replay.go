package chat

import (
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// thoughtMax bounds a replayed thought's text.
const thoughtMax = 20000

// ACPReplay turns a recorded stream of ACP session updates (an agent's own session log,
// such as grok's updates.jsonl) into normalized events, as a live ACP chat emits them but
// message-level: an agent message's chunks coalesce into one message, closed by the next
// tool call, prompt or the end of the turn; a tool call's updates merge into one call,
// emitted on each change; thought chunks coalesce into one thought, closed by whatever
// comes next. Tool input and output are redacted.
type ACPReplay struct {
	turn    acpTurn
	n       int // messages so far, for message ids
	prompt  strings.Builder
	thought strings.Builder
}

// NewACPReplay starts a replay; prefix keeps its message ids apart from other sessions'.
func NewACPReplay(prefix string) *ACPReplay {
	r := &ACPReplay{}
	r.turn.id = prefix
	r.turn.replay = true
	return r
}

// Update applies one session/update's update object and returns its events and its
// sessionUpdate kind, so the caller handles the agent's own extensions.
func (r *ACPReplay) Update(raw jsontext.Value) ([]protocol.AgentChatEvent, string) {
	var u acpUpdate
	if unmarshal(raw, &u) != nil {
		return nil, ""
	}
	var evs []protocol.AgentChatEvent
	if u.SessionUpdate == "agent_thought_chunk" {
		if text := blockText(u.Content); strings.TrimSpace(text) != "" || r.thought.Len() > 0 {
			evs = append(evs, r.flushPrompt()...)
			evs = append(evs, r.flushMessage()...)
			r.thought.WriteString(text)
		}
		return evs, u.SessionUpdate
	}
	switch u.SessionUpdate {
	case "user_message_chunk", "agent_message_chunk", "tool_call", "tool_call_update", "plan":
		evs = append(evs, r.flushThought()...)
	}
	switch u.SessionUpdate {
	case "user_message_chunk":
		evs = append(evs, r.flushMessage()...)
		r.prompt.WriteString(blockText(u.Content))
		return evs, u.SessionUpdate
	case "agent_message_chunk":
		evs = append(evs, r.flushPrompt()...)
		text, img := blockContent(u.Content, false)
		if text == "" && img == nil {
			break
		}
		if r.turn.msgID == "" {
			r.n++
			r.turn.msgID = fmt.Sprintf("%s-m%d", r.turn.id, r.n)
		}
		if text != "" {
			r.turn.text.WriteString(text)
		}
		if img != nil {
			r.turn.images = mergeImages(r.turn.images, *img)
		}
	case "tool_call", "tool_call_update":
		evs = append(evs, r.flushPrompt()...)
		evs = append(evs, r.flushMessage()...)
		tc := r.turn.toolCall(&u)
		cp := *tc
		tc.FullInput, tc.FullInputTruncated = "", false // once
		cp.Input, cp.Output = Redact(cp.Input), Redact(cp.Output)
		if cp.Status == protocol.ToolPending {
			cp.Status = protocol.ToolRunning // recorded, so started
		}
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
		if cp.Status == protocol.ToolCompleted || cp.Status == protocol.ToolFailed {
			delete(r.turn.tools, u.ToolCallID)
		}
	case "plan":
		evs = append(evs, r.flushPrompt()...)
		plan := make([]protocol.AgentPlanItem, 0, len(u.Entries))
		for _, e := range u.Entries {
			plan = append(plan, protocol.AgentPlanItem{Text: e.Content, Status: PlanStatus(e.Status)})
		}
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventPlan, Plan: plan})
	}
	return evs, u.SessionUpdate
}

// Flush closes what is pending at the end of a turn: the prompt, the message, and tool
// calls that never finished (reported failed when the turn was cancelled or failed,
// else completed).
func (r *ACPReplay) Flush(stopReason protocol.StopReason) []protocol.AgentChatEvent {
	evs := append(r.flushThought(), r.flushPrompt()...)
	evs = append(evs, r.flushMessage()...)
	for id, tc := range r.turn.tools {
		delete(r.turn.tools, id)
		cp := *tc
		cp.Status = protocol.ToolCompleted
		if stopReason != "" && stopReason != protocol.StopEndTurn {
			cp.Status = protocol.ToolFailed
		}
		cp.Input, cp.Output = Redact(cp.Input), Redact(cp.Output)
		evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp})
	}
	return evs
}

// flushThought reports the thought chunks gathered so far as one thought (blank ones
// carry nothing).
func (r *ACPReplay) flushThought() []protocol.AgentChatEvent {
	text := strings.TrimSpace(r.thought.String())
	r.thought.Reset()
	if text == "" {
		return nil
	}
	return []protocol.AgentChatEvent{{Kind: protocol.EventThoughtDelta, Text: textutil.EllipsizeBytes(Redact(text), thoughtMax)}}
}

func (r *ACPReplay) flushPrompt() []protocol.AgentChatEvent {
	text := strings.TrimSpace(r.prompt.String())
	r.prompt.Reset()
	if text == "" {
		return nil
	}
	r.n++
	return []protocol.AgentChatEvent{{Kind: protocol.EventUserMessage, MessageID: fmt.Sprintf("%s-u%d", r.turn.id, r.n), Text: text}}
}

func (r *ACPReplay) flushMessage() []protocol.AgentChatEvent {
	if ev, ok := r.turn.flushMessage(); ok {
		ev.TurnID = ""
		return []protocol.AgentChatEvent{ev}
	}
	return nil
}
