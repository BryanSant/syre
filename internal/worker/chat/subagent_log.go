package chat

import (
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

const (
	// maxSubagentLogs caps how many sub-agents' in-memory logs one chat retains.
	maxSubagentLogs = 32
	// maxSubagentLogEvents caps normalized events kept per sub-agent in memory.
	maxSubagentLogEvents = 200
	// maxSubagentTextBuf caps buffered streamed text for a sub-agent's current reply.
	maxSubagentTextBuf = 32 << 10
)

type subagentLog struct {
	prompt    string
	agentType string
	events    []protocol.AgentChatEvent
	toolIdx   map[string]int
	truncated bool
	msgBuf    strings.Builder
	updatedAt time.Time
}

// ChatJobInfo is what the chat Manager knows in memory about a managed chat's job
// (sub-agent transcript events + prompt, or a background shell's output file) along with
// the session metadata needed to locate its on-disk store.
type ChatJobInfo struct {
	Found          bool
	Agent          string
	AgentSessionID string
	Cwd            string
	OutputFile     string
	Prompt         string
	AgentType      string
	Events         []protocol.AgentChatEvent
	Truncated      bool
}

// recordSubagentEvent captures sub-agent metadata, live wire events, and background shell
// output paths for MsgJobDetail on managed chats. c.mu must be held.
func (c *chatState) recordSubagentEvent(ev protocol.AgentChatEvent, now time.Time) {
	switch ev.Kind {
	case protocol.EventJob:
		if ev.Job != nil && ev.Job.OutputFile != "" {
			if c.jobOutputs == nil {
				c.jobOutputs = map[string]string{}
			}
			if ev.Job.ToolCallID != "" {
				c.jobOutputs[ev.Job.ToolCallID] = ev.Job.OutputFile
			}
			if ev.Job.TaskID != "" {
				c.jobOutputs[ev.Job.TaskID] = ev.Job.OutputFile
			}
		}
		return
	case protocol.EventSubagent:
		if ev.Subagent == nil || ev.Subagent.ID == "" {
			return
		}
		l := c.ensureSubLog(ev.Subagent.ID, now)
		if ev.Subagent.AgentType != "" && l.agentType == "" {
			l.agentType = ev.Subagent.AgentType
		}
		if ev.Subagent.Status == protocol.SubagentDone {
			l.flushText(now)
		}
		return
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan, protocol.EventElicitation,
		protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit, protocol.EventTurnEnd,
		protocol.EventError, protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice,
		protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}

	// Parent tool call starting a sub-agent: capture its prompt and agent type.
	if ev.ParentToolCallID == "" && ev.Kind == protocol.EventToolCall && ev.ToolCall != nil {
		tc := ev.ToolCall
		if isACPSubagentTool(tc.Name) && tc.ID != "" && tc.Input != "" {
			var in struct {
				Prompt       string `json:"prompt"`
				PromptCap    string `json:"Prompt"`
				SubagentType string `json:"subagent_type"`
				AgentType    string `json:"agent_type"`
				TypeName     string `json:"TypeName"`
			}
			if json.Unmarshal([]byte(tc.Input), &in) == nil {
				prompt := firstNonEmpty(in.Prompt, in.PromptCap)
				agentType := firstNonEmpty(in.SubagentType, in.AgentType, in.TypeName)
				if prompt != "" || agentType != "" {
					l := c.ensureSubLog(tc.ID, now)
					if prompt != "" && l.prompt == "" {
						l.prompt = prompt
					}
					if agentType != "" && l.agentType == "" {
						l.agentType = agentType
					}
				}
			}
		}
		return
	}

	if ev.ParentToolCallID == "" {
		return
	}
	l := c.ensureSubLog(ev.ParentToolCallID, now)
	switch ev.Kind {
	case protocol.EventMessageDelta:
		if ev.Text != "" && l.msgBuf.Len() < maxSubagentTextBuf {
			l.msgBuf.WriteString(ev.Text)
		}
	case protocol.EventMessage:
		text := strings.TrimSpace(ev.Text)
		if text == "" {
			text = strings.TrimSpace(l.msgBuf.String())
		}
		l.msgBuf.Reset()
		if text != "" {
			l.appendEvent(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: text, At: now.UTC()})
		}
	case protocol.EventToolCall:
		if ev.ToolCall == nil {
			return
		}
		l.flushText(now)
		cp := *ev.ToolCall
		l.appendEvent(protocol.AgentChatEvent{Kind: protocol.EventToolCall, ToolCall: &cp, At: now.UTC()})
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta, protocol.EventPlan,
		protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

func (c *chatState) ensureSubLog(id string, now time.Time) *subagentLog {
	if c.subLogs == nil {
		c.subLogs = map[string]*subagentLog{}
	}
	if l := c.subLogs[id]; l != nil {
		l.updatedAt = now
		return l
	}
	if len(c.subLogs) >= maxSubagentLogs {
		var oldestID string
		var oldestAt time.Time
		for k, v := range c.subLogs {
			if oldestID == "" || v.updatedAt.Before(oldestAt) {
				oldestID, oldestAt = k, v.updatedAt
			}
		}
		delete(c.subLogs, oldestID)
	}
	l := &subagentLog{toolIdx: map[string]int{}, updatedAt: now}
	c.subLogs[id] = l
	return l
}

func (l *subagentLog) flushText(now time.Time) {
	if l.msgBuf.Len() == 0 {
		return
	}
	text := strings.TrimSpace(l.msgBuf.String())
	l.msgBuf.Reset()
	if text != "" {
		l.appendEvent(protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: text, At: now.UTC()})
	}
}

func (l *subagentLog) appendEvent(ev protocol.AgentChatEvent) {
	if ev.Kind == protocol.EventToolCall && ev.ToolCall != nil {
		if idx, ok := l.toolIdx[ev.ToolCall.ID]; ok && idx < len(l.events) {
			l.events[idx] = ev
			return
		}
		l.toolIdx[ev.ToolCall.ID] = len(l.events)
	}
	l.events = append(l.events, ev)
	if len(l.events) > maxSubagentLogEvents {
		drop := len(l.events) - maxSubagentLogEvents
		l.events = append([]protocol.AgentChatEvent(nil), l.events[drop:]...)
		l.truncated = true
		clear(l.toolIdx)
		for i, e := range l.events {
			if e.Kind == protocol.EventToolCall && e.ToolCall != nil {
				l.toolIdx[e.ToolCall.ID] = i
			}
		}
	}
}

// ChatJobInfo returns what the manager knows about jobID in chatID.
func (m *Manager) ChatJobInfo(chatID, jobID string) ChatJobInfo {
	m.mu.Lock()
	c := m.chats[chatID]
	m.mu.Unlock()
	if c == nil {
		return ChatJobInfo{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	info := ChatJobInfo{
		Found:          true,
		Agent:          c.opts.Agent,
		AgentSessionID: firstNonEmpty(c.agentSessionID, c.opts.AgentSessionID),
		Cwd:            firstNonEmpty(c.effectiveDir, c.opts.Cwd),
		OutputFile:     c.jobOutputs[jobID],
	}
	if l := c.subLogs[jobID]; l != nil {
		info.Prompt = l.prompt
		info.AgentType = l.agentType
		info.Truncated = l.truncated
		evs := make([]protocol.AgentChatEvent, 0, len(l.events)+1)
		evs = append(evs, l.events...)
		if pending := strings.TrimSpace(l.msgBuf.String()); pending != "" {
			evs = append(evs, protocol.AgentChatEvent{Kind: protocol.EventMessage, Text: pending, At: l.updatedAt.UTC()})
		}
		for i := range evs {
			evs[i].Seq = int64(i + 1)
		}
		info.Events = evs
	}
	return info
}
