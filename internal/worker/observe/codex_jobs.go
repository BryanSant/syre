package observe

import (
	"cmp"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/textutil"
)

// Background jobs of codex sessions (SYR-GHNQ5). Codex runs commands through unified
// exec: exec_command starts one and returns after its yield time, either with the
// command's exit code or, while it still runs, with the id of its process (a unified
// exec session the model polls with write_stdin). A rollout has no record of that
// moment, but its order tells: a command that ends inside its call writes its
// CommandExecution item (process_id, exit_code) before the call's output, one still
// running writes it after. So a call whose output arrives before its commands' items
// left them running: each is a shell job (Command from the call's cmd, TaskID the
// process id when the output names it), finished by its CommandExecution item (done,
// failed with a non-zero exit code, killed without one).
//
// Sub-agents (codex's collaboration tools): spawn_agent writes a SubAgentActivity
// item "started" (id: the spawn call, agent_thread_id: the child's thread) and the
// child's end one "completed"; each is an agent job titled by its task name, running
// in the background (spawn_agent returns at once).
//
// codex writes no per-job output file, so nothing registers an output rule.

const codexJobsMax = 64

var (
	// codexSessionRe finds the unified exec session ids an exec output names: the JSON
	// result of a JavaScript cell ("session_id":123) or exec_command's text ("Process
	// running with session ID 123").
	codexSessionRe = regexp.MustCompile(`(?:"session_id"\s*:\s*"?|session ID )(\d+)`)
	// codexPolledRe finds the session ids a call's input polls (write_stdin).
	codexPolledRe = regexp.MustCompile(`session_id\W*(\d+)`)
)

// codexJobState is what a rollout's reader keeps between chunks.
type codexJobState struct {
	mu sync.Mutex
	// calls: exec calls in flight → the commands they started that have not ended.
	calls map[string]*codexExecCall
	// running: shell jobs started and not ended, in start order.
	running []codexShellJob
	// agents: sub-agent thread → its spawn call; ended marks those that finished.
	agents map[string]string
	ended  map[string]bool
}

type codexExecCall struct {
	cmds   []string
	polled map[string]bool
}

type codexShellJob struct {
	id, taskID, cmd string
}

// called records a model tool call that may start commands.
func (s *codexJobState) called(callID, name, input string) {
	if callID == "" || name == "shell" {
		return
	}
	cmds := codexExecCommands(name, input)
	if len(cmds) == 0 {
		return
	}
	if s.calls == nil || len(s.calls) >= codexJobsMax {
		s.calls = map[string]*codexExecCall{}
	}
	c := &codexExecCall{cmds: cmds, polled: map[string]bool{}}
	for _, m := range codexPolledRe.FindAllStringSubmatch(input, -1) {
		c.polled[m[1]] = true
	}
	s.calls[callID] = c
}

// returned is a call's output: its commands still running became background jobs.
func (s *codexJobState) returned(callID, output string) []*protocol.AgentJob {
	c := s.calls[callID]
	if c == nil {
		return nil
	}
	delete(s.calls, callID)
	if len(c.cmds) == 0 {
		return nil
	}
	var ids []string
	for _, m := range codexSessionRe.FindAllStringSubmatch(output, -1) {
		if !c.polled[m[1]] {
			ids = append(ids, m[1])
		}
	}
	var out []*protocol.AgentJob
	for i, cmd := range c.cmds {
		j := codexShellJob{id: callID, cmd: cmd}
		if len(c.cmds) > 1 {
			j.id = callID + "#" + strconv.Itoa(i+1)
		}
		if len(ids) == len(c.cmds) {
			j.taskID = ids[i]
		}
		if len(s.running) >= codexJobsMax {
			s.running = s.running[1:]
		}
		s.running = append(s.running, j)
		out = append(out, &protocol.AgentJob{ToolCallID: j.id, TaskID: j.taskID, Kind: protocol.JobShell,
			Command: redactCut(cmd, claudeJobCommandMax), Background: true, Status: protocol.JobRunning})
	}
	return out
}

// commandEnded is a CommandExecution item: the end of a background job, or of a command
// still inside its call.
func (s *codexJobState) commandEnded(it codexRecItem) *protocol.AgentJob {
	script := strings.TrimSpace(codexCommandLine(it.Command))
	for i, j := range s.running {
		if it.ProcessID != "" && j.taskID == it.ProcessID || j.taskID == "" && j.cmd == script {
			s.running = append(s.running[:i], s.running[i+1:]...)
			return &protocol.AgentJob{ToolCallID: j.id, TaskID: cmp.Or(j.taskID, it.ProcessID),
				Status: codexJobStatus(it.Status, it.ExitCode), ExitCode: it.ExitCode}
		}
	}
	// A command that ended inside its call: it is no job.
	for _, c := range s.calls {
		for i, cmd := range c.cmds {
			if cmd == script {
				c.cmds = append(c.cmds[:i], c.cmds[i+1:]...)
				return nil
			}
		}
	}
	return nil
}

// codexJobStatus is how a command ended: done, failed (a non-zero exit), killed (no
// exit code).
func codexJobStatus(status string, exit *int) protocol.JobState {
	switch {
	case exit != nil && *exit == 0:
		return protocol.JobDone
	case exit != nil:
		return protocol.JobFailed
	case status == "completed":
		return protocol.JobDone
	}
	return protocol.JobKilled
}

// subagent is a SubAgentActivity item: a sub-agent's start, end, or new message.
func (s *codexJobState) subagent(it codexRecItem) *protocol.AgentJob {
	if it.AgentThreadID == "" {
		return nil
	}
	if s.agents == nil || len(s.agents) >= codexJobsMax {
		s.agents, s.ended = map[string]string{}, map[string]bool{}
	}
	switch it.Kind {
	case "started":
		if it.ID == "" {
			return nil
		}
		s.agents[it.AgentThreadID] = it.ID
		delete(s.ended, it.AgentThreadID)
		return &protocol.AgentJob{ToolCallID: it.ID, TaskID: it.AgentThreadID, Kind: protocol.JobAgent,
			Title: textutil.EllipsizeBytes(textutil.FirstLine(codexAgentName(it.AgentPath)), 160), Background: true, Status: protocol.JobRunning}
	case "interacted":
		// A new message: a finished sub-agent works again.
		delete(s.ended, it.AgentThreadID)
		return &protocol.AgentJob{TaskID: it.AgentThreadID, Status: protocol.JobRunning}
	case "completed", "interrupted":
		if s.ended[it.AgentThreadID] {
			return nil // closing a sub-agent that already finished
		}
		s.ended[it.AgentThreadID] = true
		st := protocol.JobDone
		if it.Kind == "interrupted" {
			st = protocol.JobKilled
		}
		return &protocol.AgentJob{TaskID: it.AgentThreadID, Status: st}
	}
	return nil
}

// codexAgentName is a sub-agent's task name from its path (/root/fix_tests → fix_tests).
func codexAgentName(p string) string {
	if p == "" || p == "/" {
		return "Sub-agent"
	}
	return path.Base(p)
}

// codexExecCommands lists the commands a tool call runs: the exec_command calls of a
// JavaScript cell, an exec_command's cmd, a shell call's script.
func codexExecCommands(name, input string) []string {
	var cmds []string
	for _, m := range codexCmdRe.FindAllStringSubmatch(input, 5) {
		var s string
		if unmarshal([]byte(`"`+m[1]+`"`), &s) != nil {
			s = m[1]
		}
		if s = strings.TrimSpace(s); s != "" {
			cmds = append(cmds, s)
		}
	}
	if len(cmds) == 0 && (name == "shell" || name == "exec_command") {
		var a struct {
			Cmd     string   `json:"cmd"`
			Command []string `json:"command"`
		}
		if unmarshal([]byte(input), &a) == nil {
			if s := strings.TrimSpace(cmp.Or(a.Cmd, codexCommandLine(a.Command))); s != "" {
				cmds = append(cmds, s)
			}
		}
	}
	return cmds
}
