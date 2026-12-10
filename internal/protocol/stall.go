package protocol

import (
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// Stall handling (docs/design/stall-handling.md): syred reports, per hosted session, when
// it last saw each kind of progress; the hub classifies every live session (active,
// waiting for the user, in a declared wait, quiet) on a wall clock and deals with a quiet
// one by a fixed ladder of notes, an interrupt, an Orchestrator wake and, for automatic
// work, a stalled ending. No model judges whether a session is stuck, and Syre never
// reads an agent's prose to decide anything.

// SessionProgress is what syred saw of one hosted session's progress, sent in every
// heartbeat (WorkerHeartbeatPayload.Progress). Exactly one of ChatID and TaskID is set.
// Times are the last moment each signal was seen (zero: never).
type SessionProgress struct {
	ChatID string `json:"chat_id,omitempty"`
	TaskID string `json:"task_id,omitempty"`
	// StreamAt is the agent's last event (an engine event of a chat; terminal output of
	// a PTY session) and ToolDoneAt the last tool call it completed.
	StreamAt   time.Time `json:"stream_at,omitzero"`
	ToolDoneAt time.Time `json:"tool_done_at,omitzero"`
	// CPUAt, IOAt and OutputAt are the last time any command of the session (its
	// foreground command or a background shell, not the agent process itself) kept
	// using CPU (sustained use: a probe's burst is not counted), did I/O, or wrote
	// output. CPUKnown / IOKnown say whether the OS reports them.
	CPUAt    time.Time `json:"cpu_at,omitzero"`
	IOAt     time.Time `json:"io_at,omitzero"`
	OutputAt time.Time `json:"output_at,omitzero"`
	CPUKnown bool      `json:"cpu_known,omitzero"`
	IOKnown  bool      `json:"io_known,omitzero"`
	// JobAt is the last time one of its jobs started or finished, or a job the agent
	// reports (a sub-agent, a task) changed state. A process going busy or idle is not
	// counted: a polling loop does that between probes.
	JobAt time.Time `json:"job_at,omitzero"`
	// TurnActive: a turn runs (a chat's engine turn; a PTY session is always mid-turn
	// while its agent runs).
	TurnActive bool `json:"turn_active,omitzero"`
	// Foreground is the command the running turn waits on, when there is one.
	Foreground *CommandProgress `json:"foreground,omitzero"`
	// Jobs are its unfinished background jobs (at most MaxJobs).
	Jobs []JobProgress `json:"jobs,omitempty"`
}

// Key identifies the session: "chat:<id>" or "task:<id>".
func (p SessionProgress) Key() string {
	if p.ChatID != "" {
		return "chat:" + p.ChatID
	}
	return "task:" + p.TaskID
}

// ProcessProgress is the activity of one command's process tree.
type ProcessProgress struct {
	PID      int       `json:"pid,omitzero"`
	CPUAt    time.Time `json:"cpu_at,omitzero"`
	IOAt     time.Time `json:"io_at,omitzero"`
	OutputAt time.Time `json:"output_at,omitzero"`
	CPUKnown bool      `json:"cpu_known,omitzero"`
	IOKnown  bool      `json:"io_known,omitzero"`
	// ExitedAt is when its process exited (the tool call still running).
	ExitedAt time.Time `json:"exited_at,omitzero"`
}

// CommandProgress is the foreground command of a running turn: the agent's running
// command tool call and, when one was matched, its shell process.
type CommandProgress struct {
	ToolCallID string    `json:"tool_call_id"`
	Command    string    `json:"command,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	ProcessProgress
}

// JobProgress is one unfinished background job (a shell or a sub-agent).
type JobProgress struct {
	ID          string    `json:"id"`
	Kind        NodeKind  `json:"kind"`
	State       NodeState `json:"state"`
	Command     string    `json:"command,omitempty"` // command line or title
	AgentTaskID string    `json:"agent_task_id,omitempty"`
	ToolCallID  string    `json:"tool_call_id,omitempty"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	Since       time.Time `json:"since,omitzero"`
	ProcessProgress
}

// Activity is the latest moment p shows any activity of its own (CPU, I/O, output).
func (p ProcessProgress) Activity() time.Time {
	return latest(p.CPUAt, p.IOAt, p.OutputAt)
}

// latest returns the latest of ts.
func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// Latest returns the latest of ts (zero when all are zero).
func Latest(ts ...time.Time) time.Time { return latest(ts...) }

func quoteShort(s string) string {
	return "`" + textutil.Clip(s, 60) + "`"

}

// QuoteCommand renders a command for a note or card ("`npm test`", capped).
func QuoteCommand(s string) string { return quoteShort(s) }

// --- what each engine can do (docs/design/stall-handling.md, engine capability table) ---

// EngineCanSteer reports whether Syre can deliver a message to agent's session while a
// turn runs, without interrupting it (codex app-server turn/steer; pi's RPC prompt with
// streamingBehavior "steer"; the mock). The agent sees it at its next model request; the
// engine reports EventSteerHeard then.
func EngineCanSteer(agent string) bool {
	switch agent {
	case "codex", "pi", "mock":
		return true
	}
	return false
}

// EngineCanInterrupt reports whether Syre can interrupt agent's running turn and keep the
// session and its context (claude control interrupt, codex turn/interrupt, ACP
// session/cancel, the mock). Every chat engine can; a PTY session is not interrupted.
func EngineCanInterrupt(agent string) bool {
	return agent != "" && agent != "shell"
}
