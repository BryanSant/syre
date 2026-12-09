package observe

import (
	"cmp"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// copilotJobRecord is what copilotJobs reads from a record's data, parsed apart from
// copilotData so that a field of an unexpected type in one never drops the other.
type copilotJobRecord struct {
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Arguments  struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		Mode        string `json:"mode"`
	} `json:"arguments"`
	Result *struct {
		Content           string `json:"content"`
		StructuredContent struct {
			ShellID string `json:"shellId"`
		} `json:"structuredContent"`
	} `json:"result"`
	ShellExecution *struct {
		ExitCode *int `json:"exitCode"`
	} `json:"shellExecution"`
	// Kind is a system.notification's subject.
	Kind *struct {
		Type     string `json:"type"`
		ShellID  string `json:"shellId"`
		ExitCode *int   `json:"exitCode"`
	} `json:"kind"`
	// subagent.started / completed / failed.
	AgentName        string `json:"agentName"`
	AgentDisplayName string `json:"agentDisplayName"`
	AgentDescription string `json:"agentDescription"`
	AgentType        string `json:"agentType"`
	ExecutionMode    string `json:"executionMode"`
	Cancelled        bool   `json:"cancelled"`
}

// copilotShellEnd is the end of shell shellID: done on exit code 0, failed on another.
func copilotShellEnd(shellID string, exit *int) *protocol.AgentJob {
	j := &protocol.AgentJob{TaskID: shellID, Status: protocol.JobDone}
	if exit != nil {
		n := *exit
		j.ExitCode = &n
		if n != 0 {
			j.Status = protocol.JobFailed
		}
	}
	return j
}

// copilotJobs is what one events.jsonl record says about background jobs (SYR-DG0M2),
// as copilot 1.0.117 writes them:
//
//   - tool.execution_start of bash (or powershell) with arguments.mode "async" starts a
//     shell; its tool.execution_complete ("<command started in background with shellId:
//     N>", result.structuredContent.shellId) gives its id (shell ids count up per session);
//   - the shell ends with a system.notification of kind shell_completed (or
//     shell_detached_completed) {shellId, exitCode}, or with a read_bash that finds it
//     done (shellExecution.exitCode beside structuredContent.shellId); stop_bash
//     ("<command with id: N stopped>") kills it. A sync shell's own completion looks like
//     read_bash's: it is skipped when its start is in these lines (tools, by call id),
//     and otherwise ignored by the consumer, as no job has its id;
//   - subagent.started {toolCallId, agentName, agentDisplayName, agentDescription,
//     agentType, executionMode sync|background}, on a record whose agentId is the
//     sub-agent's id, starts a sub-agent; subagent.completed / subagent.failed
//     {toolCallId, cancelled} end it.
//
// copilot keeps no per-job output file (the agent reads output with read_bash), so jobs
// name none and copilot registers no output rule.
func copilotJobs(e copilotEvent, tools map[string]*protocol.AgentToolCall) []*protocol.AgentJob {
	switch e.Type {
	case "tool.execution_start", "tool.execution_complete", "system.notification",
		"subagent.started", "subagent.completed", "subagent.failed":
	default:
		return nil
	}
	var d copilotJobRecord
	if unmarshal(e.Data, &d) != nil {
		return nil
	}
	switch e.Type {
	case "tool.execution_start":
		if (d.ToolName == "bash" || d.ToolName == "powershell") && d.Arguments.Mode == "async" && d.ToolCallID != "" {
			return []*protocol.AgentJob{{ToolCallID: d.ToolCallID, Kind: protocol.JobShell,
				Title: textutil.EllipsizeBytes(textutil.FirstLine(d.Arguments.Description), 160), Command: redactCut(d.Arguments.Command, claudeJobCommandMax),
				Background: true, Status: protocol.JobRunning}}
		}
	case "tool.execution_complete":
		r := d.Result
		if r == nil || r.StructuredContent.ShellID == "" {
			return nil
		}
		id := r.StructuredContent.ShellID
		switch {
		case strings.HasPrefix(r.Content, "<command started in background") && d.ToolCallID != "":
			return []*protocol.AgentJob{{ToolCallID: d.ToolCallID, TaskID: id}}
		case copilotStopped(r.Content):
			return []*protocol.AgentJob{{TaskID: id, Status: protocol.JobKilled}}
		case d.ShellExecution != nil:
			if tc := tools[d.ToolCallID]; tc != nil && tc.Name != "read_bash" && tc.Name != "read_powershell" {
				return nil // a shell run in the foreground
			}
			return []*protocol.AgentJob{copilotShellEnd(id, d.ShellExecution.ExitCode)}
		}
	case "system.notification":
		if k := d.Kind; k != nil && k.ShellID != "" && (k.Type == "shell_completed" || k.Type == "shell_detached_completed") {
			return []*protocol.AgentJob{copilotShellEnd(k.ShellID, k.ExitCode)}
		}
	case "subagent.started":
		if d.ToolCallID != "" {
			return []*protocol.AgentJob{{ToolCallID: d.ToolCallID, TaskID: e.AgentID, Kind: protocol.JobAgent,
				Title:     textutil.EllipsizeBytes(textutil.FirstLine(cmp.Or(d.AgentDescription, d.AgentDisplayName)), 160),
				AgentType: cmp.Or(d.AgentType, d.AgentName), Background: d.ExecutionMode == "background",
				Status: protocol.JobRunning}}
		}
	case "subagent.completed", "subagent.failed":
		if d.ToolCallID == "" {
			return nil
		}
		j := &protocol.AgentJob{ToolCallID: d.ToolCallID, Status: protocol.JobDone}
		switch {
		case d.Cancelled:
			j.Status = protocol.JobKilled
		case e.Type == "subagent.failed":
			j.Status = protocol.JobFailed
		}
		return []*protocol.AgentJob{j}
	}
	return nil
}

// copilotStopped reports stop_bash's result text: "<command with id: N stopped>".
func copilotStopped(content string) bool {
	c := strings.TrimSpace(content)
	return strings.HasPrefix(c, "<command with id:") && strings.HasSuffix(c, " stopped>")
}
