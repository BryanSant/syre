package observe

import (
	"cmp"
	"encoding/json/jsontext"
	"regexp"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/chat"
)

// agy's background jobs (SYR-1157K). agy runs two kinds of work in the background, both
// recorded in the conversation's steps (checked on agy 1.5.19):
//
//   - a shell: a run_command call (132; args CommandLine, WaitMsBeforeAsync) that runs
//     past its wait goes async. Its step then gains field 148 (1 the task id,
//     "<conversation>/task-<idx>", 2 the file URI of its log,
//     brain/<conversation>/.system_generated/tasks/task-<idx>.log, 4 the command, 7 a
//     summary, 8 when it went async) and stays running (status 2) until the command
//     ends, while the model goes on with later steps. manage_task {Action, TaskId}
//     inspects it (status), types into it (send_input) or kills it (kill);
//   - a sub-agent: invoke_subagent {Prompt, Role, TypeName} starts it and returns at
//     once; its result (140.2.6, an InvokeSubagent Any: 2.2.1) names the sub-agent's
//     own conversation, <dir>/conversations/<id>.db, whose blob names the parent
//     (field 5).
//
// Either one's end comes back as a message, a 101 step whose 114 holds it: 3 its kind,
// 4.3 the sender, 4.4 its text, 4.12.1.3 the tool call it answers. A shell's is a
// "task_notification" from its task id: `Task id "…" finished with result:` and the
// command's result ("Command exited with code N." somewhere near its top), or `… was
// canceled with result:`; a "Background command is still running after …" one ends
// nothing. A sub-agent's is an "agent_message" from its conversation id.
//
// A shell's TaskID is its task id without the conversation ("task-44"): unique within
// the conversation, and the name its log file ends in. A sub-agent's is its
// conversation id.

// agyTaskLog is where agy writes a background shell's output.
var agyTaskLog = regexp.MustCompile(`/brain/[A-Za-z0-9_-]+/\.system_generated/tasks/(task-[0-9]+)\.log$`)

func init() {
	RegisterJobOutput("agy", MatchJobOutput(agyTaskLog))
}

// agyTaskID is a task id's job id: "task-N" for one of the conversation's own tasks
// ("<sessionID>/task-N"), "" for anything else.
func agyTaskID(sessionID, id string) string {
	rest, ok := strings.CutPrefix(id, sessionID+"/")
	if !ok || !strings.HasPrefix(rest, "task-") || strings.Contains(rest, "/") {
		return ""
	}
	return rest
}

// agyBackgrounded reports whether a step is a run_command that went async: its command
// runs on while the conversation goes on.
func agyBackgrounded(st agyStep) bool {
	return st.Type == 132 && pbString(st.Payload, 5, 4, 2) == "run_command" && pbBytes(st.Payload, 148) != nil
}

// agyCallJob is the job a type-132 step's tool call starts or ends (nil: none): an async
// run_command starts a shell, an invoke_subagent that returned starts a sub-agent, and a
// manage_task kill that returned ends a shell.
func agyCallJob(sessionID string, st agyStep, tc *protocol.AgentToolCall) *protocol.AgentJob {
	var a struct {
		CommandLine string `json:"CommandLine"`
		Summary     string `json:"toolSummary"`
		Action      string `json:"Action"`
		TaskID      string `json:"TaskId"`
		Prompt      string `json:"Prompt"`
		Role        string `json:"Role"`
		TypeName    string `json:"TypeName"`
	}
	_ = unmarshal(jsontext.Value(pbBytes(st.Payload, 5, 4, 3)), &a)
	switch tc.Name {
	case "run_command":
		task := pbBytes(st.Payload, 148)
		id := agyTaskID(sessionID, pbString(task, 1))
		if task == nil || id == "" {
			return nil
		}
		cmd := cmp.Or(pbString(task, 4), a.CommandLine)
		return &protocol.AgentJob{ToolCallID: tc.ID, TaskID: id, Kind: protocol.JobShell,
			Title: textutil.EllipsizeBytes(textutil.FirstLine(cmp.Or(pbString(task, 7), a.Summary)), 160), Command: redactCut(cmd, claudeJobCommandMax),
			Background: true, Status: protocol.JobRunning, OutputFile: fileURIPath(pbString(task, 2))}
	case "invoke_subagent":
		if st.Status != agyDone {
			return nil
		}
		child := agySubagentID(st.Payload)
		if child == "" {
			return nil
		}
		return &protocol.AgentJob{ToolCallID: tc.ID, TaskID: child, Kind: protocol.JobAgent,
			Title: textutil.EllipsizeBytes(textutil.FirstLine(cmp.Or(a.Role, a.Prompt)), 160), AgentType: a.TypeName, Background: true,
			Status: protocol.JobRunning}
	case "manage_task":
		id := agyTaskID(sessionID, a.TaskID)
		if st.Status != agyDone || a.Action != "kill" || id == "" {
			return nil
		}
		return &protocol.AgentJob{TaskID: id, Status: protocol.JobKilled}
	}
	return nil
}

// agySubagentResult finds the sub-agent's conversation id in invoke_subagent's result
// text, where the structured result is missing.
var agySubagentResult = regexp.MustCompile(`"conversationId":\s*"([A-Za-z0-9_-]+)"`)

// agySubagentID is the conversation an invoke_subagent step started ("" if none).
func agySubagentID(p []byte) string {
	res := pbBytes(p, 140, 2)
	if anyRes := pbBytes(res, 6); strings.HasSuffix(pbString(anyRes, 1), ".InvokeSubagent") {
		if id := pbString(anyRes, 2, 2, 1); id != "" {
			return id
		}
	}
	if m := agySubagentResult.FindStringSubmatch(pbString(res, 1)); m != nil {
		return m[1]
	}
	return ""
}

// agyExitCode finds a finished command's exit code in its result.
var agyExitCode = regexp.MustCompile(`(?m)^Command exited with code (-?\d+)\.`)

// agyMessageJob is how a message (a 101 step) ends a job, with the update it makes to
// the tool call that started a shell (nil, nil: it ends none).
func agyMessageJob(sessionID string, p []byte) (*protocol.AgentJob, *protocol.AgentToolCall) {
	m := pbBytes(p, 114)
	if m == nil {
		return nil, nil
	}
	sender := pbString(m, 4, 3)
	switch pbString(m, 3) {
	case "task_notification":
		id := agyTaskID(sessionID, sender)
		text := pbString(m, 4, 4)
		if id == "" || text == "" {
			return nil, nil
		}
		call := pbBytes(m, 4, 12, 1, 3)
		j := &protocol.AgentJob{ToolCallID: pbString(call, 1), TaskID: id}
		head, result, _ := strings.Cut(text, "\n")
		switch {
		case strings.HasSuffix(head, " was canceled with result:"):
			j.Status = protocol.JobKilled
		case strings.HasSuffix(head, " finished with result:"):
			j.Status = protocol.JobDone
			if c := agyExitCode.FindStringSubmatch(result); c != nil {
				if n, err := strconv.Atoi(c[1]); err == nil {
					j.ExitCode = &n
					if n != 0 {
						j.Status = protocol.JobFailed
					}
				}
			}
		default:
			return nil, nil // still running
		}
		var tc *protocol.AgentToolCall
		if j.ToolCallID != "" {
			// The run_command step stays running until its command ends and is not read
			// again: its card ends here.
			tc = agyCallFrom(call)
			tc.Status, tc.Output = "completed", chat.Redact(textutil.EllipsizeBytes(strings.TrimSpace(result), 4000))
			if j.ExitCode != nil {
				n := *j.ExitCode
				tc.ExitCode = &n
				if n != 0 {
					tc.Status = protocol.ToolFailed
				}
			}
			if j.Status == protocol.JobKilled {
				tc.Status = protocol.ToolFailed
			}
		}
		return j, tc
	case "agent_message":
		// A sub-agent reports back by its conversation id; a task's sender has a slash.
		if sender == "" || sender == sessionID || strings.Contains(sender, "/") {
			return nil, nil
		}
		return &protocol.AgentJob{TaskID: sender, Status: protocol.JobDone}, nil
	}
	return nil, nil
}
