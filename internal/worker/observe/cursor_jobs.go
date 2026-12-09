package observe

import (
	"cmp"
	"encoding/json/jsontext"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// Background jobs of observed cursor-agent chats (SYR-QP11K), from what cursor-agent
// writes to the chat store:
//
//   - a background shell: the Shell call's result message carries
//     providerOptions.cursor.highLevelToolCallResult.output {isBackground, terminalsFolder,
//     success {shellId, pid, command, backgroundReason}} (its text says the same: "Shell
//     ID: N", "Output will be written to <terminals>/<N>.txt"). grok 2.0.15 also moves a
//     shell still running after its wait (block_until_ms) to the background: its result
//     has the same under outputDigest, isBackground false and success.backgroundReason
//     SHELL_BACKGROUND_REASON_TIMEOUT, and its text <task-id>N</task-id>,
//     <output-file>…</output-file>, <status>running</status>. The shell writes to that
//     terminal file: a "---" header (pid, cwd, command, title, status), its output, and
//     once it ends a "---" footer with exit_code. The chat records the end only when
//     cursor-agent tells the model (below), so the file is polled too (RegisterJobPoller);
//   - a sub-agent: a Task call, direct or through CallDynamicTool {toolName: "Task",
//     arguments}; its result names the agent (success.agentId, "Agent ID: …"). A
//     foreground one ends with its call; a background one (run_in_background) when
//     cursor-agent tells the model;
//   - cursor-agent tells the model a background job ended with a user message holding a
//     <system_notification> with a <task> block of "key: value" lines (kind shell or
//     subagent, status, task_id: the shell id or agent id, detail: exit_code=N), followed
//     by a <user_query> asking it to report; grok 2.0.15 with a <system-reminder>
//     'Background task "N" completed (exit code: 0).' and no query (the model still takes
//     a turn on it). That message is no prompt of the user's.
//
// A sub-agent's chat is a chat dir without meta.json, so it never shows as a session of
// its own (Discover skips it).

func init() {
	// grok 2.0's agent host writes its shells' terminals here; grok 1.x's go to
	// sessions/…/terminal/<id>.log (grok.go), which has no poller.
	RegisterJobPoller("grok", func(_ protocol.ActivityNode, file string) (protocol.JobState, *int, bool) {
		if !cursorTerminalFile.MatchString(filepath.ToSlash(file)) {
			return "", nil, false
		}
		return cursorTerminalState(file)
	})
}

// cursorTerminalFile is a background shell's terminal file:
// <config dir>/projects/<workspace slug>/terminals/<shell id>.txt.
var cursorTerminalFile = regexp.MustCompile(`/projects/[^/]+/terminals/([0-9]+)\.txt$`)

var (
	cursorShellIDText   = regexp.MustCompile(`(?m)^Shell ID: ([0-9]+)\s*$`)
	cursorShellOutText  = regexp.MustCompile(`Output will be written to ((?:[A-Za-z]:[/\\]|/)[^\r\n]+?[/\\]terminals[/\\][0-9]+\.txt)`)
	cursorAgentIDText   = regexp.MustCompile(`Agent ID: ([0-9A-Za-z-]+)`)
	cursorNotifyExit    = regexp.MustCompile(`exit_code=(-?[0-9]+)`)
	cursorNotifyTaskTag = regexp.MustCompile(`(?s)<task>(.*?)</task>`)
	// grok 2.0.15's backgrounded shell (its result's text) and the reminder of its end.
	cursorTaskIDText   = regexp.MustCompile(`<task-id>([0-9]+)</task-id>`)
	cursorTaskFileText = regexp.MustCompile(`<output-file>([^<\r\n]+)</output-file>`)
	cursorReminderEnd  = regexp.MustCompile(`Background task "([^"]+)" ([A-Za-z]+)(?: \(exit code: (-?[0-9]+)\))?`)
)

// cursorToolUse is a tool call as the model made it, kept until its result.
type cursorToolUse struct {
	name string // unwrapped from CallDynamicTool
	args jsontext.Value
}

// cursorUnwrap is the tool a CallDynamicTool call runs, with its arguments (an object,
// or a string holding one); any other call as is.
func cursorUnwrap(name string, args jsontext.Value) (string, jsontext.Value) {
	if name != "CallDynamicTool" {
		return name, args
	}
	var dyn struct {
		ToolName  string         `json:"toolName"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if unmarshal(args, &dyn) != nil || dyn.ToolName == "" {
		return name, args
	}
	var s string
	if unmarshal(dyn.Arguments, &s) == nil {
		return dyn.ToolName, jsontext.Value(s)
	}
	return dyn.ToolName, dyn.Arguments
}

type cursorJobArgs struct {
	Command      string         `json:"command"`
	Description  string         `json:"description"`
	SubagentType string         `json:"subagent_type"`
	Background   jsontext.Value `json:"run_in_background"`
}

func (a cursorJobArgs) background() bool {
	return strings.Trim(string(a.Background), `" `) == "true"
}

func isCursorShell(name string) bool {
	switch strings.ToLower(name) {
	case "shell", "bash", "run_terminal_cmd":
		return true
	}
	return false
}

// cursorStartJob is the job a tool call starts as the model makes it: a sub-agent (a
// shell is only known to run in the background from its result). nil for other calls.
func cursorStartJob(id string, call cursorToolUse) *protocol.AgentJob {
	if id == "" || !strings.EqualFold(call.name, "task") {
		return nil
	}
	var a cursorJobArgs
	_ = unmarshal(call.args, &a)
	return &protocol.AgentJob{ToolCallID: id, Kind: protocol.JobAgent, Title: textutil.EllipsizeBytes(textutil.FirstLine(a.Description), 160),
		AgentType: a.SubagentType, Background: a.background(), Status: protocol.JobRunning}
}

// cursorResultOptions is the part of a tool message's providerOptions read here. Its
// output is an object for a success and a list of strings for an error (grok 2.0.15), so
// it is decoded on its own (cursorResultOutput).
type cursorResultOptions struct {
	Cursor struct {
		Result struct {
			Output       jsontext.Value `json:"output"`
			OutputDigest jsontext.Value `json:"outputDigest"`
			IsError      bool           `json:"isError"`
		} `json:"highLevelToolCallResult"`
	} `json:"cursor"`
}

// cursorResultOutput is a result's output: what a shell or a sub-agent started.
type cursorResultOutput struct {
	Success struct {
		Command          string         `json:"command"`
		ShellID          jsontext.Value `json:"shellId"`
		PID              int            `json:"pid"`
		AgentID          string         `json:"agentId"`
		BackgroundReason string         `json:"backgroundReason"`
	} `json:"success"`
	IsBackground    bool   `json:"isBackground"`
	TerminalsFolder string `json:"terminalsFolder"`
}

// background reports a shell that runs on in the background: sent there (isBackground),
// or moved there when it outlived its wait (a backgroundReason).
func (o cursorResultOutput) background() bool {
	r := o.Success.BackgroundReason
	return o.IsBackground || (r != "" && !strings.HasSuffix(r, "_UNSPECIFIED"))
}

func readCursorResultOptions(opts jsontext.Value) (cursorResultOptions, cursorResultOutput) {
	var o cursorResultOptions
	var out cursorResultOutput
	if len(opts) == 0 || unmarshal(opts, &o) != nil {
		return o, out
	}
	if unmarshal(o.Cursor.Result.Output, &out) != nil || (out.Success.ShellID == nil && out.Success.AgentID == "") {
		out = cursorResultOutput{}
		_ = unmarshal(o.Cursor.Result.OutputDigest, &out)
	}
	return o, out
}

// cursorResultFailed reports a result its message's providerOptions mark an error (grok
// 2.0.15 marks it there only, as for an interrupted shell).
func cursorResultFailed(opts jsontext.Value) bool {
	o, _ := readCursorResultOptions(opts)
	return o.Cursor.Result.IsError
}

// cursorResultJob is what a tool result adds to a job: a background shell's start (with
// its shell id and terminal file), a sub-agent's id, or a background sub-agent that
// failed to start. opts is the message's providerOptions when the result is its only
// one (they describe that one result). nil when it adds nothing.
func cursorResultJob(p cursorPart, call cursorToolUse, opts jsontext.Value, text string) *protocol.AgentJob {
	id := p.ToolCallID
	if id == "" {
		return nil
	}
	name := call.name
	if name == "" {
		name, _ = cursorUnwrap(p.ToolName, nil)
	}
	o, out := readCursorResultOptions(opts)
	var a cursorJobArgs
	_ = unmarshal(call.args, &a)
	switch {
	case isCursorShell(name):
		if p.IsError || o.Cursor.Result.IsError {
			return nil
		}
		shellID := strings.Trim(string(out.Success.ShellID), `" `)
		file := ""
		if out.background() && validShellID(shellID) && isAbsAgentPath(out.TerminalsFolder) {
			sep := "/"
			if strings.Contains(out.TerminalsFolder, `\`) {
				sep = `\`
			}
			file = strings.TrimRight(out.TerminalsFolder, `/\`) + sep + shellID + ".txt"
		}
		if !out.background() || !validShellID(shellID) {
			// No options (an older cursor-agent, or several results in one message): the
			// result's text.
			var ok bool
			if shellID, file, ok = cursorBackgroundText(text); !ok {
				return nil
			}
		}
		cmd := cmp.Or(a.Command, out.Success.Command)
		return &protocol.AgentJob{ToolCallID: id, TaskID: shellID, Kind: protocol.JobShell,
			Title: textutil.EllipsizeBytes(textutil.FirstLine(a.Description), 160), Command: redactCut(cmd, claudeJobCommandMax),
			Background: true, Status: protocol.JobRunning, OutputFile: file, PID: out.Success.PID}
	case strings.EqualFold(name, "task"):
		if p.IsError || o.Cursor.Result.IsError {
			if a.background() {
				return &protocol.AgentJob{ToolCallID: id, Status: protocol.JobFailed}
			}
			return nil // a foreground one ends with its call
		}
		agentID := out.Success.AgentID
		if agentID == "" {
			if m := cursorAgentIDText.FindStringSubmatch(text); m != nil {
				agentID = m[1]
			}
		}
		if agentID == "" {
			return nil
		}
		return &protocol.AgentJob{ToolCallID: id, TaskID: agentID}
	}
	return nil
}

// cursorBackgroundText reads a background shell's id and terminal file from its result's
// text: cursor-agent's "Background command started… Shell ID: N… Output will be written
// to <file>", or grok 2.0.15's <task-id>N</task-id> <output-file>…</output-file>
// <status>running</status>.
func cursorBackgroundText(text string) (id, file string, ok bool) {
	if m := cursorShellIDText.FindStringSubmatch(text); m != nil && strings.HasPrefix(text, "Background command started") {
		if f := cursorShellOutText.FindStringSubmatch(text); f != nil {
			file = f[1]
		}
		return m[1], file, true
	}
	if m := cursorTaskIDText.FindStringSubmatch(text); m != nil && strings.Contains(text, "<status>running</status>") {
		if f := cursorTaskFileText.FindStringSubmatch(text); f != nil && isAbsAgentPath(f[1]) {
			file = f[1]
		}
		return m[1], file, true
	}
	return "", "", false
}

func validShellID(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// cursorNotificationJobs is how each <task> of a <system_notification> ends a job (by
// its shell or agent id: the tool call id is cut across lines). ok reports that text is
// such a notification.
func cursorNotificationJobs(text string) (jobs []*protocol.AgentJob, ok bool) {
	if strings.Contains(text, "<system-reminder>") {
		return cursorReminderJobs(text)
	}
	if !strings.Contains(text, "<system_notification>") {
		return nil, false
	}
	for _, m := range cursorNotifyTaskTag.FindAllStringSubmatch(text, -1) {
		fields := map[string]string{}
		for line := range strings.SplitSeq(m[1], "\n") {
			k, v, found := strings.Cut(line, ":")
			if k = strings.TrimSpace(k); found && fields[k] == "" {
				fields[k] = strings.TrimSpace(v)
			}
		}
		j := &protocol.AgentJob{TaskID: fields["task_id"]}
		if j.TaskID == "" {
			continue
		}
		if e := cursorNotifyExit.FindStringSubmatch(fields["detail"]); e != nil && fields["kind"] == "shell" {
			if n, err := strconv.Atoi(e[1]); err == nil {
				j.ExitCode = &n
			}
		}
		j.Status = cursorEndState(fields["status"], j.ExitCode)
		if j.Status == "" {
			continue
		}
		jobs = append(jobs, j)
	}
	return jobs, true
}

// cursorReminderJobs is how grok 2.0.15's <system-reminder> ends background tasks:
// 'Background task "N" completed (exit code: 0).' ok reports that it names one.
func cursorReminderJobs(text string) (jobs []*protocol.AgentJob, ok bool) {
	for _, m := range cursorReminderEnd.FindAllStringSubmatch(text, -1) {
		ok = true
		j := &protocol.AgentJob{TaskID: m[1]}
		if n, err := strconv.Atoi(m[3]); err == nil && m[3] != "" {
			j.ExitCode = &n
		}
		if j.Status = cursorEndState(m[2], j.ExitCode); j.Status != "" {
			jobs = append(jobs, j)
		}
	}
	return jobs, ok
}

// cursorEndState maps how cursor-agent says a job ended to a job state ("" for a state
// it doesn't name an end with).
func cursorEndState(status string, exit *int) protocol.JobState {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "succeeded", "completed", "done":
		if exit != nil && *exit != 0 {
			return protocol.JobFailed
		}
		return protocol.JobDone
	case "error", "failed", "failure":
		return protocol.JobFailed
	case "killed", "aborted", "cancelled", "canceled", "stopped", "terminated", "interrupted":
		return protocol.JobKilled
	}
	return ""
}

// cursorTerminalPeek bounds the head and tail of a terminal file read for its state.
const cursorTerminalPeek = 4 << 10

// cursorTerminalState reads a background shell's terminal file: the header's status says
// running or how it ended; the footer, written when it ends, its exit code.
func cursorTerminalState(path string) (state protocol.JobState, exit *int, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, false
	}
	head := make([]byte, min(info.Size(), cursorTerminalPeek))
	if _, err := io.ReadFull(f, head); err != nil {
		return "", nil, false
	}
	header, ok := cursorTerminalBlock(string(head), true)
	if !ok {
		return "", nil, false
	}
	tail := head
	if info.Size() > int64(len(head)) {
		tail = make([]byte, min(info.Size(), cursorTerminalPeek))
		if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil && !errors.Is(err, io.EOF) {
			return "", nil, false
		}
	}
	if footer, found := cursorTerminalBlock(string(tail), false); found && footer["exit_code"] != "" {
		if n, err := strconv.Atoi(footer["exit_code"]); err == nil {
			exit = &n
		}
	}
	status := strings.ToLower(header["status"])
	if exit == nil && status == "running" {
		return protocol.JobRunning, nil, true
	}
	if st := cursorEndState(status, exit); st != "" {
		return st, exit, true
	}
	if exit != nil { // ended, in a state not known here
		return cursorEndState("completed", exit), exit, true
	}
	return "", nil, false
}

// cursorTerminalBlock parses the "---"-fenced block of "key: value" lines at the start
// (first) or the end of s.
func cursorTerminalBlock(s string, first bool) (map[string]string, bool) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var body string
	if first {
		rest, found := strings.CutPrefix(s, "---\n")
		if !found {
			return nil, false
		}
		end := strings.Index(rest, "\n---")
		if end < 0 {
			return nil, false
		}
		body = rest[:end]
	} else {
		s = strings.TrimRight(s, " \t\r\n")
		rest, found := strings.CutSuffix(s, "\n---")
		if !found {
			return nil, false
		}
		start := strings.LastIndex(rest, "\n---\n")
		if start < 0 {
			return nil, false
		}
		body = rest[start+len("\n---\n"):]
	}
	out := map[string]string{}
	for line := range strings.SplitSeq(body, "\n") {
		k, v, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	return out, true
}
