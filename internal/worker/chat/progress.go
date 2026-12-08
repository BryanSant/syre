package chat

import (
	"context"
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Progress signals for stall handling (docs/design/stall-handling.md): the manager notes
// when each chat's engine last reported anything, completed a tool call, and which
// command tool calls of the main agent are running, with the last time one of them
// reported output. syred adds what the process tree shows and sends it to the hub in
// every heartbeat; the hub decides.

// runningCommand is a running command tool call (kind execute) of the main agent.
type runningCommand struct {
	id        string
	command   string
	startedAt time.Time
	outputAt  time.Time
	output    string
}

// ChatProgress is one chat's progress as the manager sees it.
type ChatProgress struct {
	StreamAt   time.Time
	ToolDoneAt time.Time
	TurnActive bool
	// Foreground is the newest running command tool call (nil: none).
	Foreground *CommandCall
}

// CommandCall is a running command tool call.
type CommandCall struct {
	ToolCallID string
	Command    string
	StartedAt  time.Time
	OutputAt   time.Time
}

// streamProgress reports whether an engine event is the agent doing something (not the
// engine's own bookkeeping: status, usage, rate limits, readiness).
func streamProgress(kind protocol.ChatEventKind) bool {
	switch kind {
	case protocol.EventStatus, protocol.EventUsage, protocol.EventRateLimit, protocol.EventSessionReady,
		protocol.EventSteerHeard, protocol.EventMachineSwitched, protocol.EventContinued:
		return false
	case protocol.EventMessageDelta, protocol.EventMessage, protocol.EventThoughtDelta, protocol.EventToolCall,
		protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventTurnEnd,
		protocol.EventSubagent, protocol.EventJob, protocol.EventError, protocol.EventUserMessage,
		protocol.EventTitle, protocol.EventNotice, protocol.EventSyreNote:
	}
	return true
}

// noteProgress folds an engine event into the chat's progress signals. c.mu is held.
func (c *chatState) noteProgress(ev protocol.AgentChatEvent, now time.Time) {
	if streamProgress(ev.Kind) {
		c.streamAt = now
	}
	switch ev.Kind {
	case protocol.EventTurnEnd, protocol.EventError:
		c.commands = nil
	case protocol.EventToolCall:
		tc := ev.ToolCall
		if tc == nil || tc.ID == "" {
			return
		}
		switch tc.Status {
		case protocol.ToolCompleted, protocol.ToolFailed:
			c.toolDoneAt = now
			delete(c.commands, tc.ID)
			return
		case protocol.ToolPending, protocol.ToolRunning, "":
		}
		if ev.ParentToolCallID != "" || !isCommandCall(tc) {
			return
		}
		if c.commands == nil {
			c.commands = map[string]*runningCommand{}
		}
		rc := c.commands[tc.ID]
		if rc == nil {
			rc = &runningCommand{id: tc.ID, startedAt: now}
			c.commands[tc.ID] = rc
		}
		if cmd := commandOf(tc); cmd != "" {
			rc.command = cmd
		}
		if tc.Output != "" && tc.Output != rc.output {
			rc.output, rc.outputAt = tc.Output, now
		}
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta, protocol.EventMessage,
		protocol.EventThoughtDelta, protocol.EventPlan, protocol.EventElicitation, protocol.EventElicitationOK,
		protocol.EventUsage, protocol.EventRateLimit, protocol.EventSubagent, protocol.EventJob,
		protocol.EventUserMessage, protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard,
		protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// isCommandCall reports a tool call that runs a command (a shell).
func isCommandCall(tc *protocol.AgentToolCall) bool {
	if tc.Kind == protocol.ToolExecute {
		return true
	}
	switch strings.ToLower(tc.Name) {
	case "bash", "shell", "run_shell_command", "commandexecution", "command_execution", "powershell":
		return true
	}
	return false
}

// commandOf is the command line of a command tool call: its input's "command" (a string
// or an argv list), else its title without the "Run: " prefix.
func commandOf(tc *protocol.AgentToolCall) string {
	if in := strings.TrimSpace(tc.Input); strings.HasPrefix(in, "{") {
		var v struct {
			Command any `json:"command"`
		}
		if json.Unmarshal([]byte(in), &v) == nil {
			switch c := v.Command.(type) {
			case string:
				if s := strings.TrimSpace(c); s != "" {
					return s
				}
			case []any:
				parts := make([]string, 0, len(c))
				for _, p := range c {
					if s, ok := p.(string); ok {
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					return strings.Join(parts, " ")
				}
			}
		}
	}
	t := strings.TrimSpace(tc.Title)
	if rest, ok := strings.CutPrefix(t, "Run: "); ok {
		return strings.TrimSpace(rest)
	}
	return t
}

// Progress returns every chat's progress (chat id → progress).
func (m *Manager) Progress() map[string]ChatProgress {
	m.mu.Lock()
	chats := make([]*chatState, 0, len(m.chats))
	for _, c := range m.chats {
		chats = append(chats, c)
	}
	m.mu.Unlock()
	out := make(map[string]ChatProgress, len(chats))
	for _, c := range chats {
		c.mu.Lock()
		p := ChatProgress{StreamAt: c.streamAt, ToolDoneAt: c.toolDoneAt, TurnActive: c.turnActive}
		var fg *runningCommand
		for _, rc := range c.commands {
			if fg == nil || rc.startedAt.After(fg.startedAt) {
				fg = rc
			}
		}
		if fg != nil && c.turnActive {
			p.Foreground = &CommandCall{ToolCallID: fg.id, Command: fg.command, StartedAt: fg.startedAt, OutputAt: fg.outputAt}
		}
		c.mu.Unlock()
		out[c.id] = p
	}
	return out
}

// doSteer delivers a steer into the running turn. With no turn running (it ended
// meanwhile) or an engine that takes no message during a turn, the steer is dropped: the
// hub never hears it was heard and its ladder goes on. Run on the chat goroutine.
func (m *Manager) doSteer(c *chatState, p protocol.AgentChatPrompt) {
	c.mu.Lock()
	active := c.turnActive
	sess := c.sess
	running := c.turnID
	c.mu.Unlock()
	st, ok := sess.(Steerer)
	if !active || !ok || sess == nil {
		m.log.Debug("steer dropped", "chat_id", c.id, "turn_active", active)
		return
	}
	p.TurnID = running
	if err := st.Steer(context.Background(), p); err != nil {
		m.log.Debug("steer refused", "chat_id", c.id, "err", err)
	}
}
