package protocol

import (
	"strconv"
	"time"
)

// Session activity: what an agent session is doing right now (thinking, running a tool,
// writing its reply, waiting for the user, ...), for the live-work views. syred derives
// it from the engine stream (chat sessions) or the agent's session log (PTY tasks); the hub
// fills in what only it knows (queued, suspended) and what it learns from observed sessions.
// See docs/design/activity.md.

// MsgSessionActivity (worker->hub) carries one SessionActivity. syred rate-limits it
// per session (see internal/worker/activity); the hub fans it out to browsers as a
// fleet.update of kind "activity".
const MsgSessionActivity = "session.activity"

// ActivityState is what a session is doing (SessionActivity.State).
type ActivityState string

const (
	ActivityThinking ActivityState = "thinking" // the model is reasoning, or a turn waits on the model
	ActivityWorking  ActivityState = "working"  // a tool call is running (Tool, Label)
	ActivitySpeaking ActivityState = "speaking" // the model streams its reply (TokensPerSec)
	ActivityAsking   ActivityState = "asking"   // waiting for the user: question, permission, ask_user
	ActivityBlocked  ActivityState = "blocked"  // suspended, paused or held: it can't continue on its own
	ActivityQueued   ActivityState = "queued"   // accepted but not running yet (no machine yet, engine starting)
	ActivityDone     ActivityState = "done"     // the turn or task ended normally
	ActivityError    ActivityState = "error"    // the turn or task failed (Label says why)
)

// ActivityReadyLabel is the Label of an ActivityDone session that has not taken a prompt
// yet (a new chat, an agent CLI just started or cleared). The web app keys on it to show
// "ready" instead of "done", and holds no settlement for it.
const ActivityReadyLabel = "Ready"

// ActivitySource is where a session's activity came from (SessionActivity.Source), from
// the most to the least precise.
type ActivitySource string

const (
	ActivitySourceStream  ActivitySource = "stream"      // the engine's structured event stream (chat sessions)
	ActivitySourceLog     ActivitySource = "session_log" // the agent's session log and PTY output (PTY tasks)
	ActivitySourceHook    ActivitySource = "hook"        // agent hooks of a session started outside Syre
	ActivitySourcePassive ActivitySource = "passive"     // process/transcript inspection of an observed session
	ActivitySourceHub     ActivitySource = "hub"         // derived by the hub from task/chat status
)

// SessionActivity is the live activity of one session: a chat (ChatID) or a task (TaskID).
type SessionActivity struct {
	ChatID string `json:"chat_id,omitempty"`
	TaskID string `json:"task_id,omitempty"`
	// WorkerID is set by the hub (the reporting worker).
	WorkerID string `json:"worker_id,omitempty"`

	State ActivityState `json:"state"`
	// Tool is the running tool's name (working) and Label a short human line: the tool
	// call's title ("Run: go test ./..."), the question being asked, the error.
	// Tool calls running at the same time are joined in Label with nowline.Separator.
	Tool  string `json:"tool,omitempty"`
	Label string `json:"label,omitempty"`
	// Summary is the readable "now" line for a working session ("running tests",
	// "editing wc.py"), set by the hub from Tool and Label with paths shortened against
	// the session's checkout (internal/nowline). Label stays the raw line.
	Summary string `json:"summary,omitempty"`
	// Settlement is the last paragraph of the agent's final reply when a turn completes
	// (State == ActivityDone), cleaned of Markdown and capped at MaxSettlementRunes.
	// Shown on Live Work done rows and in their hover tooltip before transitioning to idle.
	Settlement string `json:"settlement,omitempty"`
	// TokensPerSec is the reply's output rate while speaking (estimated from the streamed
	// text, about 4 characters per token).
	TokensPerSec float64 `json:"tokens_per_sec,omitzero"`
	// Coarse marks a best-effort state from a weak signal (session log, hooks, process
	// inspection): transitions may be late or skipped.
	Coarse bool           `json:"coarse,omitzero"`
	Source ActivitySource `json:"source,omitempty"`

	// Waiting marks a parent that only waits on its sub-agents (every running tool call
	// is a sub-agent's): the views draw a plain grey ring and let the sub-agent dots move.
	Waiting bool `json:"waiting,omitzero"`

	// Shells counts the shell processes running under the session's agent (from its
	// process tree, so background shells count), and ShellsBusy those running a command.
	// Shells left running after the session ended still count until they exit.
	// ShellList details at most MaxShellList of them (Shells stays the exact count).
	Shells     int         `json:"shells,omitzero"`
	ShellsBusy int         `json:"shells_busy,omitzero"`
	ShellList  []ShellInfo `json:"shell_list,omitempty"`

	// Jobs are the session's background shells and sub-agents as one list (SYR-G96YR):
	// what the agent reports (a background Bash call, an Agent/Task call, or a folded child
	// process) matched with the shells of the process tree, which every agent has. A shell
	// no agent reported is a job too. Finished jobs stay a short while with their result.
	// At most MaxJobs.
	Jobs []BackgroundJob `json:"jobs,omitempty"`

	// Since is when the current State (and Tool) began; At is when this was derived.
	Since time.Time `json:"since"`
	At    time.Time `json:"at"`
}

// MaxShellList caps SessionActivity.ShellList (activity frames go to every browser).
const MaxShellList = 12

// MaxJobs caps SessionActivity.Jobs.
const MaxJobs = 16

// JobKind is what a background job is (BackgroundJob.Kind, AgentJob.Kind).
type JobKind string

const (
	JobShell JobKind = "shell"
	JobAgent JobKind = "agent" // a sub-agent
)

// JobState is where a background job is (BackgroundJob.State, AgentJob.Status). A
// running sub-agent's is what it does, as its ActivityState names it (thinking,
// working, speaking, asking).
type JobState string

const (
	JobRunning  JobState = "running"  // a shell runs a command, or a job whose detail is unknown runs
	JobIdle     JobState = "idle"     // a shell waits (no command running in it)
	JobThinking JobState = "thinking" // a sub-agent: ActivityThinking
	JobWorking  JobState = "working"  // a sub-agent: ActivityWorking
	JobSpeaking JobState = "speaking" // a sub-agent: ActivitySpeaking
	JobAsking   JobState = "asking"   // a sub-agent: ActivityAsking
	JobDone     JobState = "done"     // finished normally (ExitCode 0 for a shell)
	JobFailed   JobState = "failed"   // finished with an error or a non-zero exit code
	JobKilled   JobState = "killed"   // stopped by the agent, the user or Syre
)

// SubagentJobState is the job state of a sub-agent doing a: "" for an activity a running
// sub-agent does not report (blocked, queued, done, error).
func SubagentJobState(a ActivityState) JobState {
	switch a {
	case ActivityThinking:
		return JobThinking
	case ActivityWorking:
		return JobWorking
	case ActivitySpeaking:
		return JobSpeaking
	case ActivityAsking:
		return JobAsking
	case ActivityBlocked, ActivityQueued, ActivityDone, ActivityError:
	}
	return ""
}

// JobSource is who reported a background job (BackgroundJob.Source).
type JobSource string

const (
	JobSourceAgent   JobSource = "agent"   // only the agent reported it (no process seen yet, or a sub-agent)
	JobSourceProcess JobSource = "process" // only seen in the process tree
	JobSourceBoth    JobSource = "both"    // reported by the agent and matched to a process
)

// BackgroundJob is one shell or sub-agent a session runs beside its main loop.
type BackgroundJob struct {
	// ID is stable for the job's life: the tool call that started it, else
	// "pid:<pid>:<start unix ms>" for a shell only the process tree shows.
	ID   string  `json:"id"`
	Kind JobKind `json:"kind"`
	// Title is the readable line: the call's description, else the shell's summary.
	Title string `json:"title,omitempty"`
	// Command is a shell job's command line (capped); Summary its readable line, set by
	// the hub with internal/nowline.
	Command string   `json:"command,omitempty"`
	Summary string   `json:"summary,omitempty"`
	State   JobState `json:"state"`
	// Label says what a running sub-agent does now ("Grep: SetShells").
	Label     string    `json:"label,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// Since is when State last changed; EndedAt is set once it finished.
	Since   time.Time `json:"since"`
	EndedAt time.Time `json:"ended_at,omitzero"`
	// ExitCode is a finished shell's exit status, when the agent said.
	ExitCode *int `json:"exit_code,omitempty"`
	// ToolCallID is the agent's tool call that started it; AgentTaskID the agent's own id
	// for the background job (claude's background task or agent id).
	ToolCallID  string `json:"tool_call_id,omitempty"`
	AgentTaskID string `json:"agent_task_id,omitempty"`
	// AgentType is a sub-agent's type ("general-purpose", "Explore").
	AgentType string `json:"agent_type,omitempty"`
	// Background: it runs on after its tool call returned.
	Background bool `json:"background,omitzero"`
	// PID and ProcStartedAt identify the shell process (Kill), when one was matched.
	PID           int       `json:"pid,omitzero"`
	ProcStartedAt time.Time `json:"proc_started_at,omitzero"`
	// Dangling: the shell outlived its session (or the agent let go of it).
	Dangling bool `json:"dangling,omitzero"`
	// HasOutput: the worker can read the job's output (a shell's output file) or its
	// transcript (a sub-agent), for MsgJobDetail.
	HasOutput bool      `json:"has_output,omitzero"`
	Source    JobSource `json:"source,omitempty"`
}

// Finished reports whether the job ended.
func (j BackgroundJob) Finished() bool {
	return j.State == JobDone || j.State == JobFailed || j.State == JobKilled
}

// ActiveAgent reports whether j is a running (non-finished) sub-agent job.
func (j BackgroundJob) ActiveAgent() bool {
	return j.Kind == JobAgent && !j.Finished()
}

// ActiveAgents returns the running sub-agent jobs on a.
func (a SessionActivity) ActiveAgents() []BackgroundJob {
	var out []BackgroundJob
	for _, j := range a.Jobs {
		if j.ActiveAgent() {
			out = append(out, j)
		}
	}
	return out
}

// HasActiveAgents reports whether any sub-agent job is currently running on a.
func (a SessionActivity) HasActiveAgents() bool {
	for _, j := range a.Jobs {
		if j.ActiveAgent() {
			return true
		}
	}
	return false
}

// SameJobs reports whether a and b show the same jobs (ignoring timestamps).
func SameJobs(a, b []BackgroundJob) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ID != y.ID || x.Kind != y.Kind || x.State != y.State || x.Label != y.Label || x.Title != y.Title || x.Command != y.Command ||
			x.PID != y.PID || x.Dangling != y.Dangling || x.HasOutput != y.HasOutput || x.AgentTaskID != y.AgentTaskID ||
			x.AgentType != y.AgentType || x.Background != y.Background ||
			(x.ExitCode == nil) != (y.ExitCode == nil) || x.ExitCode != nil && *x.ExitCode != *y.ExitCode {
			return false
		}
	}
	return true
}

// The ownership tree (docs/design/activity.md, "The ownership tree"): everything a
// session's agent runs beside its main loop, as nodes that each name their parent. A node
// whose ParentID is "" hangs directly under the session's own row; any other ParentID is
// the ID of another node of the same session. syred builds the tree (internal/worker/
// ownership) and never sends a node whose parent it does not send; the hub and the web
// render it as it is.

// NodeKind is what a node of a session's ownership tree is.
type NodeKind string

const (
	// NodeSubagent is an in-process sub-agent of the session's agent (claude's Agent
	// call, agy's invoke_subagent, a codex thread): Title, AgentType, its live State and
	// Label.
	NodeSubagent NodeKind = "subagent"
	// NodeAgent is another agent CLI process started under the session's agent (claude
	// running `grok -p` in a shell): Agent names it; its own shells hang under it.
	NodeAgent NodeKind = "agent"
	// NodeShell is a shell process: a tool call's, or one left running in the background.
	NodeShell NodeKind = "shell"
	// NodeServer is a long-lived helper the agent runs for its own use (an MCP or LSP
	// server), not a command.
	NodeServer NodeKind = "server"
)

// NodeState is where a node is. A running sub-agent's (or nested agent's) is what it
// does: thinking, working, speaking, asking.
type NodeState string

const (
	NodeRunning  NodeState = "running"  // a shell runs a command; a process whose detail is unknown runs
	NodeIdle     NodeState = "idle"     // a shell or agent waits (nothing running in it)
	NodeThinking NodeState = "thinking" // an agent reasons, or waits on its model
	NodeWorking  NodeState = "working"  // an agent runs a tool call (Label)
	NodeSpeaking NodeState = "speaking" // an agent writes its reply
	NodeAsking   NodeState = "asking"   // an agent waits for the user (Label: the question)
	NodeDone     NodeState = "done"     // finished normally (ExitCode 0 for a shell)
	NodeFailed   NodeState = "failed"   // finished with an error or a non-zero exit code
	NodeKilled   NodeState = "killed"   // stopped by the agent, the user or Syre
)

// NodeSource says who reported a node.
type NodeSource string

const (
	NodeSourceAgent   NodeSource = "agent"   // only the agent reported it (a sub-agent, a shell not matched to a process yet)
	NodeSourceProcess NodeSource = "process" // only seen in the process tree
	NodeSourceBoth    NodeSource = "both"    // reported by the agent and matched to its process
)

// MaxNodes caps a session's ownership tree (activity frames go to every browser). When
// there are more, finished leaves go first, then the newest leaves: a node is never sent
// without its parent.
const MaxNodes = 32

// ActivityNode is one node of a session's ownership tree.
type ActivityNode struct {
	// ID is stable for the node's life: the tool call that started it (a sub-agent, a
	// background shell the agent reported), else "pid:<pid>:<start unix ms>" for a
	// process.
	ID string `json:"id"`
	// ParentID is the node it hangs under; "" for the session's own row.
	ParentID string   `json:"parent_id,omitempty"`
	Kind     NodeKind `json:"kind"`
	// Title is the readable line: a sub-agent's description, a nested agent's
	// conversation title; else the hub's Summary of Command.
	Title string `json:"title,omitempty"`
	// Command is a process's command line (cleaned, capped); Summary its readable line,
	// set by the hub with internal/nowline.
	Command string    `json:"command,omitempty"`
	Summary string    `json:"summary,omitempty"`
	State   NodeState `json:"state"`
	// Label says what a running agent does now ("Grep: SetShells"), or what it asks.
	Label string `json:"label,omitempty"`
	// Agent names a NodeAgent's CLI ("grok").
	Agent string `json:"agent,omitempty"`
	// ConversationID is a NodeAgent's current conversation, when its agent's store is
	// read: its detail (MsgNodeDetail) is that conversation.
	ConversationID string `json:"conversation_id,omitempty"`
	// StartedAt is when the node started: the process's start, the tool call's time. Zero
	// when unknown: never shown as an age.
	StartedAt time.Time `json:"started_at,omitzero"`
	// Since is when State last changed; EndedAt is set once it finished.
	Since   time.Time `json:"since,omitzero"`
	EndedAt time.Time `json:"ended_at,omitzero"`
	// ExitCode is a finished shell's exit status, when the agent said.
	ExitCode *int `json:"exit_code,omitempty"`
	// ToolCallID is the agent's tool call that started it; AgentTaskID the agent's own id
	// for it (claude's background task or agent id).
	ToolCallID  string `json:"tool_call_id,omitempty"`
	AgentTaskID string `json:"agent_task_id,omitempty"`
	// AgentType is a sub-agent's type ("general-purpose", "Explore").
	AgentType string `json:"agent_type,omitempty"`
	// Background: it runs on after its tool call returned.
	Background bool `json:"background,omitzero"`
	// PID and ProcStartedAt identify the node's process (Kill), when it has one.
	PID           int       `json:"pid,omitzero"`
	ProcStartedAt time.Time `json:"proc_started_at,omitzero"`
	// Dangling: the process outlived its session (or the agent let go of it).
	Dangling bool `json:"dangling,omitzero"`
	// HasOutput: the worker can read the node's output (a shell's output file) or its
	// transcript (an agent), for MsgNodeDetail.
	HasOutput bool       `json:"has_output,omitzero"`
	Source    NodeSource `json:"source,omitempty"`
}

// Finished reports whether the node ended.
func (n ActivityNode) Finished() bool {
	switch n.State {
	case NodeDone, NodeFailed, NodeKilled:
		return true
	case NodeRunning, NodeIdle, NodeThinking, NodeWorking, NodeSpeaking, NodeAsking:
	}
	return false
}

// IsAgent reports whether the node is an agent (a sub-agent or a nested agent process).
func (n ActivityNode) IsAgent() bool {
	switch n.Kind {
	case NodeSubagent, NodeAgent:
		return true
	case NodeShell, NodeServer:
	}
	return false
}

// ProcNodeID is the ID of a node only the process tree shows.
func ProcNodeID(pid int, start time.Time) string {
	if start.IsZero() {
		return "pid:" + strconv.Itoa(pid)
	}
	return "pid:" + strconv.Itoa(pid) + ":" + strconv.FormatInt(start.UnixMilli(), 10)
}

// SameNodes reports whether a and b show the same tree (ignoring timestamps).
func SameNodes(a, b []ActivityNode) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ID != y.ID || x.ParentID != y.ParentID || x.Kind != y.Kind || x.State != y.State || x.Label != y.Label ||
			x.Title != y.Title || x.Command != y.Command || x.Agent != y.Agent || x.ConversationID != y.ConversationID ||
			x.PID != y.PID || x.Dangling != y.Dangling || x.HasOutput != y.HasOutput || x.AgentTaskID != y.AgentTaskID ||
			x.AgentType != y.AgentType || x.Background != y.Background ||
			(x.ExitCode == nil) != (y.ExitCode == nil) || x.ExitCode != nil && *x.ExitCode != *y.ExitCode {
			return false
		}
	}
	return true
}

// ShellInfo is one shell process of a session.
type ShellInfo struct {
	PID int `json:"pid"`
	// Command is the shell's command line, cleaned of agent wrappers (claude's snapshot
	// sourcing, eval quoting) and capped; Summary is its readable line ("running tests"),
	// set by the hub with internal/nowline.
	Command string `json:"command"`
	Summary string `json:"summary,omitempty"`
	// StartedAt is the process start time (with PID it identifies the process).
	StartedAt time.Time `json:"started_at"`
	// Busy: the shell runs a command (a non-shell child process, or CPU use).
	Busy bool `json:"busy,omitzero"`
	// Since is when Busy last changed (age of the current busy / idle spell).
	Since time.Time `json:"since"`
	// Dangling: the shell is no longer under the session's agent (the session ended, or
	// the agent let go of it) but still runs.
	Dangling bool `json:"dangling,omitzero"`
}

// SameDetail reports whether a and b show the same shells and jobs (ignoring timestamps).
func (a SessionActivity) SameDetail(b SessionActivity) bool {
	if !SameJobs(a.Jobs, b.Jobs) {
		return false
	}
	if a.Waiting != b.Waiting || a.Shells != b.Shells || a.ShellsBusy != b.ShellsBusy ||
		len(a.ShellList) != len(b.ShellList) {
		return false
	}
	for i := range a.ShellList {
		x, y := a.ShellList[i], b.ShellList[i]
		if x.PID != y.PID || x.Busy != y.Busy || x.Dangling != y.Dangling || x.Command != y.Command {
			return false
		}
	}
	return true
}

// Key identifies the session: "chat:<id>" or "task:<id>".
func (a SessionActivity) Key() string {
	if a.ChatID != "" {
		return "chat:" + a.ChatID
	}
	return "task:" + a.TaskID
}

// MsgSessionShellKill (hub → worker) terminates shells of a session (the user's Kill /
// Clean up all in Fleet). The worker kills only processes it still attributes to that
// session (same pid and start time), each with its whole process tree, and reports the
// new shell count through session.activity.
const MsgSessionShellKill = "session.shell.kill"

// SessionShellKill names the session and the shells to kill (empty Shells: all of them).
type SessionShellKill struct {
	ChatID string `json:"chat_id,omitempty"`
	TaskID string `json:"task_id,omitempty"`
	// ExternalID names an observed session (its agent's own id): the worker tracks its
	// shells under that, not under the hub's task id.
	ExternalID string       `json:"external_id,omitempty"`
	Shells     []ShellIdent `json:"shells,omitempty"`
}

// ShellIdent identifies one shell process: pid plus start time (guards against pid reuse).
type ShellIdent struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// Key identifies the session ("chat:<id>" / "task:<id>" / "ext:<external id>").
func (k SessionShellKill) Key() string {
	if k.ExternalID != "" {
		return ExternalShellKey(k.ExternalID)
	}
	if k.ChatID != "" {
		return "chat:" + k.ChatID
	}
	return "task:" + k.TaskID
}

// ActivityTerminal reports whether state ends the turn or task (done, error).
func ActivityTerminal(state ActivityState) bool {
	return state == ActivityDone || state == ActivityError
}

// ExternalShellKey is the key syred tracks an observed session's shells under.
func ExternalShellKey(externalID string) string { return "ext:" + externalID }

// MsgExternalSessionJobs (worker → hub) carries an observed session's shells and
// background jobs whenever they change: the hub puts them on the session's activity.
const MsgExternalSessionJobs = "worker.external_session.jobs"

// ExternalSessionJobs is an observed session's current shells and jobs.
type ExternalSessionJobs struct {
	ExternalID string          `json:"external_id"`
	Shells     int             `json:"shells,omitzero"`
	ShellsBusy int             `json:"shells_busy,omitzero"`
	ShellList  []ShellInfo     `json:"shell_list,omitempty"`
	Jobs       []BackgroundJob `json:"jobs,omitempty"`
}

// MsgJobDetail (hub → worker request, answered with the same type and id) reads one
// background job's detail when a browser expands it: a shell's output so far, a
// sub-agent's prompt and steps.
const MsgJobDetail = "session.job.detail"

// JobDetailRequest names the job: an observed session by ExternalID, or a managed chat
// by ChatID, plus the job's ID.
type JobDetailRequest struct {
	ExternalID string `json:"external_id,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	JobID      string `json:"job_id"`
}

// JobDetail is a job's detail, or why there is none (Available false, Reason).
type JobDetail struct {
	JobID     string `json:"job_id"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// Output is the end of a shell job's output (OutputTruncated: earlier output was
	// left out), redacted.
	Output          string `json:"output,omitempty"`
	OutputTruncated bool   `json:"output_truncated,omitzero"`
	// Prompt, AgentType and Events describe a sub-agent: what it was asked, its type,
	// and its latest steps (tool calls, messages) as transcript events.
	Prompt    string           `json:"prompt,omitempty"`
	AgentType string           `json:"agent_type,omitempty"`
	Events    []AgentChatEvent `json:"events,omitempty"`
	// EventsTruncated: earlier steps were left out.
	EventsTruncated bool `json:"events_truncated,omitzero"`
}
