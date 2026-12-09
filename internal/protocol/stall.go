package protocol

import (
	"fmt"
	"strings"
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

// --- the hub's view -----------------------------------------------------------------

// StallState is where a session is on the stall ladder (SessionStall.State). A live
// session is exactly one of the first four; the last three are what Syre did about a
// quiet one.
type StallState string

const (
	StallActive      StallState = "active"       // a progress signal within the quiet window
	StallWaitingUser StallState = "waiting_user" // a question is pending, or a user's session waits for its next message
	StallDeclared    StallState = "declared"     // in a declared wait that has not passed its deadline
	StallQuiet       StallState = "quiet"        // no progress for the quiet window
	StallPaused      StallState = "paused"       // the clock is stopped: suspended, machine offline, or the session starting
	StallInterrupted StallState = "interrupted"  // Syre interrupted the turn (quiet, inert command) and delivered the note
	StallStalled     StallState = "stalled"      // the attempt ended as stalled
)

// StallShape is what a quiet session waits on (SessionStall.Shape).
type StallShape string

const (
	StallBetweenTurns StallShape = "between_turns" // the turn ended expecting an unfinished job to wake it
	StallMidTurn      StallShape = "mid_turn"      // a turn runs with a silent foreground command or a silent agent
)

// CommandState is a foreground command's activity (SessionStall.CommandState), from its
// CPU and I/O.
type CommandState string

const (
	CommandWorking CommandState = "working" // it keeps using CPU (sustained, not a probe's burst)
	CommandPolling CommandState = "polling" // I/O without CPU: it is still talking to something
	CommandInert   CommandState = "inert"   // neither, or its process already exited
	CommandUnknown CommandState = "unknown" // the OS does not say
)

// SessionStall is the hub's stall record of one session, broadcast as fleet.update kind
// "stall" and in the fleet snapshot. The Plan board card and the Work view show it.
type SessionStall struct {
	ChatID  string `json:"chat_id,omitempty"`
	TaskID  string `json:"task_id,omitempty"`
	IssueID string `json:"issue_id,omitempty"`
	// Automatic: an issue run or Orchestrator-dispatched work (the whole ladder applies);
	// otherwise a session the user drives (notes only, never interrupted or ended).
	Automatic bool       `json:"automatic,omitzero"`
	State     StallState `json:"state"`
	Shape     StallShape `json:"shape,omitempty"`
	// QuietSince is the last progress (the start of the quiet clock); Quiet how long the
	// clock has run (pauses left out; hub only: browsers count from QuietSince).
	QuietSince time.Time     `json:"quiet_since,omitzero"`
	Quiet      time.Duration `json:"-"`
	// Subject is what the session waits on ("`npm test`", "2 background jobs", "the
	// agent"), CommandState its foreground command's activity, Facts the sentence Syre
	// tells the session and shows the user.
	Subject      string       `json:"subject,omitempty"`
	CommandState CommandState `json:"command_state,omitempty"`
	Facts        string       `json:"facts,omitempty"`
	// Paused says why the clock is stopped ("suspended", "offline", "question", "starting").
	Paused string `json:"paused,omitempty"`
	// Wait is the session's declared wait, while one holds.
	Wait *DeclaredWait `json:"wait,omitzero"`
	// The ladder so far.
	Notes          int       `json:"notes,omitzero"`
	LastNoteAt     time.Time `json:"last_note_at,omitzero"`
	NoteDelivered  bool      `json:"note_delivered,omitzero"`
	NoteHeard      bool      `json:"note_heard,omitzero"`
	InterruptedAt  time.Time `json:"interrupted_at,omitzero"`
	OrchestratorAt time.Time `json:"orchestrator_at,omitzero"`
	StalledAt      time.Time `json:"stalled_at,omitzero"`
	At             time.Time `json:"at"`
}

// Key identifies the session ("chat:<id>" or "task:<id>").
func (s SessionStall) Key() string {
	if s.ChatID != "" {
		return "chat:" + s.ChatID
	}
	return "task:" + s.TaskID
}

// WaitKind is how a session declared a wait (DeclaredWait.Kind).
type WaitKind string

const (
	WaitFor   WaitKind = "wait_for"   // Syre does the waiting and wakes the session
	WaitingOn WaitKind = "waiting_on" // the session keeps its own watcher and says until when
)

// ConditionKind is what a wait condition checks (WaitCondition.Kind).
type ConditionKind string

const (
	ConditionTime     ConditionKind = "time"      // a moment (At)
	ConditionJob      ConditionKind = "job"       // one of the session's jobs or processes exits (Job)
	ConditionIssue    ConditionKind = "issue"     // another issue reaches a status (Issue, Status)
	ConditionCIChecks ConditionKind = "ci_checks" // CI checks of a pull request finish (Repo, PR)
)

// WaitOutcome is how a declared wait resolved (DeclaredWait.Outcome).
type WaitOutcome string

const (
	WaitMet      WaitOutcome = "met"       // the condition was met
	WaitFailed   WaitOutcome = "failed"    // the condition resolved the other way (checks failed)
	WaitTimedOut WaitOutcome = "timed_out" // the deadline passed
	WaitEnded    WaitOutcome = "ended"     // the session moved on (a new declaration, progress, the run ended)
)

// WaitCondition is something Syre can check itself, by hub or daemon code, at zero tokens.
type WaitCondition struct {
	Kind ConditionKind `json:"kind"`
	// At is the moment of a time condition.
	At time.Time `json:"at,omitzero"`
	// Job names one of the session's jobs (its id, the agent's id for it, its pid or its
	// command); JobID is the job it matched when declared.
	Job   string `json:"job,omitempty"`
	JobID string `json:"job_id,omitempty"`
	// Issue (an id or short id) and the Status it should reach ("" = any of review,
	// done, failed, canceled).
	Issue  string `json:"issue,omitempty"`
	Status string `json:"status,omitempty"`
	// Repo (a repo name Syre knows or a git remote URL) and the pull request number.
	Repo string `json:"repo,omitempty"`
	PR   int    `json:"pr,omitzero"`
}

// Text is the condition in a few words ("CI checks of PR 12", "15:40").
func (c WaitCondition) Text() string {
	switch c.Kind {
	case ConditionTime:
		return c.At.Local().Format("15:04")
	case ConditionJob:
		return "job " + quoteShort(c.Job) + " to exit"
	case ConditionIssue:
		if c.Status != "" {
			return "issue " + c.Issue + " to reach " + c.Status
		}
		return "issue " + c.Issue + " to finish"
	case ConditionCIChecks:
		return fmt.Sprintf("CI checks of PR %d", c.PR)
	}
	return string(c.Kind)
}

// DeclaredWait is a wait a session declared with wait_for or waiting_on.
type DeclaredWait struct {
	Kind WaitKind `json:"kind"`
	// What the session says it waits for, in its words (shown, never interpreted).
	What      string         `json:"what,omitempty"`
	Condition *WaitCondition `json:"condition,omitzero"`
	// DeclaredAt and Until bound the wait; Extensions record every later Until.
	DeclaredAt time.Time       `json:"declared_at"`
	Until      time.Time       `json:"until"`
	Extensions []WaitExtension `json:"extensions,omitempty"`
	// Capped: Until was cut to the per-attempt cap on declared waiting (automatic work).
	Capped bool `json:"capped,omitzero"`
	// ResolvedAt, Outcome and Detail are set once Syre saw the condition resolve (or the
	// deadline pass); Told says the session was told.
	ResolvedAt time.Time   `json:"resolved_at,omitzero"`
	Outcome    WaitOutcome `json:"outcome,omitempty"`
	Detail     string      `json:"detail,omitempty"`
	Told       bool        `json:"told,omitzero"`
}

// WaitExtension is one extension of a declared wait.
type WaitExtension struct {
	At    time.Time `json:"at"`
	Until time.Time `json:"until"`
}

// Holds reports whether the wait still holds at now (not resolved, before its deadline).
func (w *DeclaredWait) Holds(now time.Time) bool {
	return w != nil && w.ResolvedAt.IsZero() && now.Before(w.Until)
}

// Label is the card line's object: "CI checks of PR 12" or the session's own words.
func (w DeclaredWait) Label() string {
	if w.Condition != nil && w.Condition.Kind != ConditionTime {
		return w.Condition.Text()
	}
	if s := strings.TrimSpace(w.What); s != "" {
		return s
	}
	if w.Condition != nil {
		return "until " + w.Condition.Text()
	}
	return "a declared wait"
}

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
