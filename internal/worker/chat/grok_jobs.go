package chat

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// grokJobCommandMax bounds a background shell's command in a job event.
const grokJobCommandMax = 2000

// grokTaskUpdate is grok's _x.ai/session/update (grok 1.x; _x.ai/session_notification
// from 2.0) for a background shell (SYR-KN6ZV):
//
//   - task_backgrounded {tool_call_id, task_id, command, cwd, output_file, description,
//     background_reason}: a shell moved to the background (asked for, or by a timeout);
//   - task_completed {task_snapshot {task_id, command, output_file, exit_code, signal,
//     explicitly_killed, ...}, will_wake}: it ended.
//
// and for a sub-agent (SYR-F1E85; checked against grok 2.0.5's real frames):
//
//   - subagent_spawned {subagent_id, child_session_id, parent_session_id, parent_prompt_id,
//     subagent_type, description, model, ...}: a sub-agent started;
//   - subagent_finished {subagent_id, child_session_id, status (completed, ...), output,
//     error, duration_ms, tool_calls, turns, ...}: it ended.
type grokTaskUpdate struct {
	SessionUpdate string `json:"sessionUpdate"`
	ToolCallID    string `json:"tool_call_id"`
	TaskID        string `json:"task_id"`
	Command       string `json:"command"`
	OutputFile    string `json:"output_file"`
	Description   string `json:"description"`
	SubagentID    string `json:"subagent_id"`
	SubagentType  string `json:"subagent_type"`
	Label         string `json:"label"`
	Task          string `json:"task"`
	Error         any    `json:"error"`
	Status        string `json:"status"`
	Snapshot      *struct {
		TaskID           string `json:"task_id"`
		ExitCode         *int   `json:"exit_code"`
		ExplicitlyKilled bool   `json:"explicitly_killed"`
	} `json:"task_snapshot"`
}

// GrokTaskJob turns the update of a grok _x.ai/session/update into the job step it
// says: a running sub-agent (JobAgent, titled by its description) for subagent_spawned
// and its end for subagent_finished (failed when grok reports an error or a failed
// status, else done); a running background shell for task_backgrounded; for task_completed the end of
// that shell (killed when grok says it killed it, else failed on a non-zero or missing
// exit code, else done). Any other update gives nil. Shared by the managed chat and the
// observer.
func GrokTaskJob(update jsontext.Value) *protocol.AgentJob {
	var u grokTaskUpdate
	if json.Unmarshal(update, &u) != nil {
		return nil
	}
	switch u.SessionUpdate {
	case "subagent_spawned":
		if u.SubagentID == "" {
			return nil
		}
		title, _, _ := strings.Cut(strings.TrimSpace(cmp.Or(u.Description, u.Task, u.Label, u.SubagentType)), "\n")
		return &protocol.AgentJob{TaskID: u.SubagentID, Kind: protocol.JobAgent,
			Title:     textutil.EllipsizeBytes(Redact(strings.TrimSpace(title)), 160),
			AgentType: u.SubagentType, Background: true, Status: protocol.JobRunning}
	case "subagent_finished":
		if u.SubagentID == "" {
			return nil
		}
		j := &protocol.AgentJob{TaskID: u.SubagentID, Status: protocol.JobDone}
		switch st := strings.ToLower(u.Status); {
		case st == "cancelled" || st == "canceled" || st == "killed":
			j.Status = protocol.JobKilled
		case st == "failed" || st == "error" || (u.Error != nil && u.Error != "" && u.Error != false):
			j.Status = protocol.JobFailed
		}
		return j
	case "task_backgrounded":
		if u.TaskID == "" {
			return nil
		}
		title, _, _ := strings.Cut(strings.TrimSpace(u.Description), "\n")
		return &protocol.AgentJob{ToolCallID: u.ToolCallID, TaskID: u.TaskID, Kind: protocol.JobShell,
			Title:   textutil.EllipsizeBytes(Redact(strings.TrimSpace(title)), 160),
			Command: Redact(textutil.EllipsizeBytes(u.Command, grokJobCommandMax)), Background: true,
			Status: protocol.JobRunning, OutputFile: u.OutputFile}
	case "task_completed":
		s := u.Snapshot
		if s == nil || s.TaskID == "" {
			return nil
		}
		j := &protocol.AgentJob{TaskID: s.TaskID, Status: protocol.JobDone}
		if s.ExitCode != nil {
			n := *s.ExitCode
			j.ExitCode = &n
		}
		switch {
		case s.ExplicitlyKilled:
			j.Status = protocol.JobKilled
		case s.ExitCode == nil || *s.ExitCode != 0:
			j.Status = protocol.JobFailed
		}
		return j
	}
	return nil
}

// onGrokUpdate handles grok's own session notifications (_x.ai/session/update, or
// _x.ai/session_notification from grok 2.0) that
// matter to the chat: background shells starting and ending. They outlive the turn, so
// they go out between turns too; a session/load's replay is not followed (its jobs
// ended long ago), nor are a sub-agent's.
func (s *acpSession) onGrokUpdate(params jsontext.Value) {
	var p struct {
		SessionID string         `json:"sessionId"`
		Update    jsontext.Value `json:"update"`
	}
	if unmarshal(params, &p) != nil {
		return
	}
	j := GrokTaskJob(p.Update)
	if j == nil {
		return
	}
	s.mu.Lock()
	own := p.SessionID == "" || p.SessionID == s.sessionID || s.sessionID == "" || s.connecting
	skip := s.loading || !own
	s.mu.Unlock()
	if skip {
		return
	}
	s.emitEv(protocol.AgentChatEvent{Kind: protocol.EventJob, Job: j})
}
