package chat

import (
	"cmp"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// acpJobTracker turns an ACP agent's tool-call updates into background-job steps
// (EventJob) and sub-agent lifecycle events (EventSubagent), for an agent whose ACP
// stream has no notifications of its own for them. One per session; called under the
// session's lock (acpSession.trackJobs).
type acpJobTracker interface {
	update(u *acpUpdate) []protocol.AgentChatEvent
}

// trackJobs feeds a tool_call / tool_call_update to the adapter's job tracker
// (acpAdapter.jobs), made on first use; nil when the adapter has none or a session/load
// replays history (s.mu held).
func (s *acpSession) trackJobs(u *acpUpdate) []protocol.AgentChatEvent {
	if s.ad.jobs == nil || s.loading || u.SessionUpdate != "tool_call" && u.SessionUpdate != "tool_call_update" {
		return nil
	}
	if s.jobs == nil {
		s.jobs = s.ad.jobs()
	}
	return s.jobs.update(u)
}

// copilotACPJobs is copilot's job tracker (SYR-DG0M2). copilot --acp (1.0.117) sends no
// notification for background work (no system.notification, no subagent.* events: the
// session's events.jsonl has them, the ACP stream doesn't), but its tool calls tell it:
//
//   - a bash call with rawInput {command, description, mode "async"} starts a shell; its
//     completion's rawOutput.structuredContent.shellId is the shell's id;
//   - a tool call whose rawOutput.contents has {type "shell_exit", shellId, exitCode} ends
//     that shell (read_bash finding it done, including the one copilot runs by itself
//     when the shell exits); a stop_bash ("<command with id: N stopped>") kills it;
//   - a task call, rawInput {description, prompt, agent_type, name, mode sync|background},
//     starts a sub-agent. A sync one ends with its call. A background one's call returns
//     "Agent started in background with agent_id: X"; it ends when a read_agent of X
//     reports it finished ("status: idle", completed, failed, cancelled).
type copilotACPJobs struct {
	shells   map[string]bool   // async bash calls not yet completed
	fg       map[string]bool   // sync bash calls not yet completed (their exit is no job's)
	tasks    map[string]bool   // task calls not yet completed → background
	agents   map[string]string // background agent id → its task call id
	readings map[string]string // read_agent calls not yet completed → agent id
}

func newCopilotACPJobs() acpJobTracker {
	return &copilotACPJobs{shells: map[string]bool{}, fg: map[string]bool{}, tasks: map[string]bool{}, agents: map[string]string{}, readings: map[string]string{}}
}

// copilotTrackMax bounds each map of copilotACPJobs; copilotJobCommandMax a background
// shell's command in a job event.
const (
	copilotTrackMax      = 256
	copilotJobCommandMax = 2000
)

var (
	copilotAgentStarted = regexp.MustCompile(`agent_id: ([A-Za-z0-9_-]+)`)
	copilotAgentStatus  = regexp.MustCompile(`status: ([a-z_]+)`)
)

// copilotJobEvents collects the job and sub-agent events one update produces.
type copilotJobEvents []protocol.AgentChatEvent

// job adds a background-job step.
func (evs *copilotJobEvents) job(j *protocol.AgentJob) {
	*evs = append(*evs, protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
}

// sub adds a sub-agent lifecycle event.
func (evs *copilotJobEvents) sub(sa *protocol.AgentSubagent) {
	*evs = append(*evs, protocol.AgentChatEvent{Kind: protocol.EventSubagent, Subagent: sa})
}

// copilotToolOutput is the part of a copilot tool call's rawOutput the tracker reads.
type copilotToolOutput struct {
	Content           string `json:"content"`
	StructuredContent struct {
		ShellID string `json:"shellId"`
	} `json:"structuredContent"`
	Contents []struct {
		Type     string `json:"type"`
		ShellID  string `json:"shellId"`
		ExitCode *int   `json:"exitCode"`
	} `json:"contents"`
}

// update turns one tool_call / tool_call_update into job and sub-agent events: the
// call's input may start a shell or sub-agent, and its completion may end them.
func (c *copilotACPJobs) update(u *acpUpdate) []protocol.AgentChatEvent {
	id := u.ToolCallID
	if id == "" {
		return nil
	}
	var evs copilotJobEvents
	c.noteCall(&evs, id, u)
	st := ""
	if u.Status != nil {
		st = *u.Status
	}
	if st != "completed" && st != "failed" {
		return evs
	}
	c.noteDone(&evs, id, st, u)
	return evs
}

// noteCall records what tool call id is from its rawInput: an async shell or a
// sub-agent task (each starting a job or sub-agent), a sync shell or a read_agent.
func (c *copilotACPJobs) noteCall(evs *copilotJobEvents, id string, u *acpUpdate) {
	job, sub := evs.job, evs.sub
	var in struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		Mode        string `json:"mode"`
		Prompt      string `json:"prompt"`
		AgentType   string `json:"agent_type"`
		Name        string `json:"name"`
		AgentID     string `json:"agent_id"`
	}
	if len(u.RawInput) > 0 && unmarshal(u.RawInput, &in) == nil {
		switch {
		case in.Command != "" && in.Mode == "async":
			if _, seen := c.shells[id]; !seen && len(c.shells) < copilotTrackMax {
				c.shells[id] = true
				job(&protocol.AgentJob{ToolCallID: id, Kind: protocol.JobShell, Title: textutil.EllipsizeBytes(textutil.FirstLine(in.Description), 160),
					Command: Redact(textutil.EllipsizeBytes(in.Command, copilotJobCommandMax)), Background: true, Status: protocol.JobRunning})
			}
		case in.Prompt != "" && in.AgentType != "":
			if _, seen := c.tasks[id]; !seen && len(c.tasks) < copilotTrackMax {
				bg := in.Mode == "background"
				c.tasks[id] = bg
				sub(&protocol.AgentSubagent{ID: id, Title: cmp.Or(in.Description, in.Name), AgentType: in.AgentType, Status: protocol.SubagentRunning, Background: bg})
			}
		case in.Command != "":
			if len(c.fg) < copilotTrackMax {
				c.fg[id] = true
			}
		case in.AgentID != "":
			if len(c.readings) < copilotTrackMax {
				c.readings[id] = in.AgentID
			}
		}
	}
}

// noteDone handles tool call id finishing with status st: it ends the shells,
// sub-agents and background agents the call started, stopped or found finished.
func (c *copilotACPJobs) noteDone(evs *copilotJobEvents, id, st string, u *acpUpdate) {
	job, sub := evs.job, evs.sub
	var out copilotToolOutput
	if len(u.RawOutput) > 0 {
		_ = unmarshal(u.RawOutput, &out)
	}
	if out.Content == "" {
		out.Content = toolContentText(u.Content)
	}
	shellID := out.StructuredContent.ShellID
	if _, ok := c.shells[id]; ok {
		delete(c.shells, id)
		switch {
		case st == "failed":
			job(&protocol.AgentJob{ToolCallID: id, Status: protocol.JobFailed})
		case shellID != "":
			job(&protocol.AgentJob{ToolCallID: id, TaskID: shellID})
		}
	}
	if bg, ok := c.tasks[id]; ok {
		delete(c.tasks, id)
		m := copilotAgentStarted.FindStringSubmatch(out.Content)
		if bg && st == "completed" && m != nil && len(c.agents) < copilotTrackMax {
			c.agents[m[1]] = id
			sub(&protocol.AgentSubagent{ID: id, TaskID: m[1], Status: protocol.SubagentRunning, Background: true})
		} else {
			sub(&protocol.AgentSubagent{ID: id, Status: protocol.SubagentDone})
		}
	}
	if aid, ok := c.readings[id]; ok {
		delete(c.readings, id)
		if call := c.agents[aid]; call != "" && st == "completed" {
			if m := copilotAgentStatus.FindStringSubmatch(out.Content); m != nil {
				switch m[1] {
				case "idle", "completed", "failed", "cancelled", "killed":
					delete(c.agents, aid)
					sub(&protocol.AgentSubagent{ID: call, Status: protocol.SubagentDone})
				}
			}
		}
	}
	fg := c.fg[id]
	delete(c.fg, id)
	for _, x := range out.Contents {
		if x.Type == "shell_exit" && x.ShellID != "" && !fg {
			j := &protocol.AgentJob{TaskID: x.ShellID, Status: protocol.JobDone}
			if x.ExitCode != nil {
				n := *x.ExitCode
				j.ExitCode = &n
				if n != 0 {
					j.Status = protocol.JobFailed
				}
			}
			job(j)
		}
	}
	if c := strings.TrimSpace(out.Content); shellID != "" && strings.HasPrefix(c, "<command with id:") && strings.HasSuffix(c, " stopped>") {
		job(&protocol.AgentJob{TaskID: shellID, Status: protocol.JobKilled})
	}
}
