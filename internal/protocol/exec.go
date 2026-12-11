package protocol

import "time"

// A fleet command (the Orchestrator's fleet_exec tool) is a shell command syred runs
// itself: no agent, no model tokens. The hub sends exec.run to each machine. Every
// command has a wall-clock limit and may have an idle limit (no output for that long);
// syred kills the command's whole process tree at either. A command that ends within the
// request's wait is answered with its result; one that does not is answered as running,
// and syred reports its end with exec.event.
const (
	MsgExecRun          = "exec.run"
	MsgExecRunResult    = "exec.run.result"
	MsgExecCancel       = "exec.cancel"
	MsgExecCancelResult = "exec.cancel.result"
	MsgExecStatus       = "exec.status"
	MsgExecStatusResult = "exec.status.result"
	MsgExecEvent        = "exec.event"
)

// ExecStatus is the state of a fleet command on one machine.
type ExecStatus string

const (
	// ExecStatusRunning: started and not yet ended.
	ExecStatusRunning ExecStatus = "running"
	// ExecStatusCompleted: exited 0.
	ExecStatusCompleted ExecStatus = "completed"
	// ExecStatusFailed: exited non-zero, or could not start.
	ExecStatusFailed ExecStatus = "failed"
	// ExecStatusTimedOut: killed at its wall-clock limit.
	ExecStatusTimedOut ExecStatus = "timed_out"
	// ExecStatusStalled: killed at its idle limit (no output for that long).
	ExecStatusStalled ExecStatus = "stalled"
	// ExecStatusCanceled: killed on request, or because syred stopped.
	ExecStatusCanceled ExecStatus = "canceled"
	// ExecStatusRejected: syred refused the request (no command, no limit, too many running).
	ExecStatusRejected ExecStatus = "rejected"
	// ExecStatusSkipped: the hub did not send it to this machine (held, drained, out of
	// the chat's machines). Set by the hub only.
	ExecStatusSkipped ExecStatus = "skipped"
	// ExecStatusUnknown: the machine has no record of the command (syred restarted, or
	// the record aged out). Set for a status or cancel request only.
	ExecStatusUnknown ExecStatus = "unknown"
)

// ExecStatuses lists every valid ExecStatus.
var ExecStatuses = []ExecStatus{
	ExecStatusRunning, ExecStatusCompleted, ExecStatusFailed, ExecStatusTimedOut, ExecStatusStalled,
	ExecStatusCanceled, ExecStatusRejected, ExecStatusSkipped, ExecStatusUnknown,
}

// Ended reports that the command ran and is over.
func (s ExecStatus) Ended() bool {
	switch s {
	case ExecStatusCompleted, ExecStatusFailed, ExecStatusTimedOut, ExecStatusStalled, ExecStatusCanceled:
		return true
	case ExecStatusRunning, ExecStatusRejected, ExecStatusSkipped, ExecStatusUnknown:
	}
	return false
}

// Limits of a fleet command, enforced by the hub (the tool's contract) and again by
// syred (a command never runs without a wall-clock limit).
const (
	ExecMaxTimeoutSeconds = 24 * 60 * 60
	// ExecDefaultOutputBytes and ExecMaxOutputBytes bound the tail of each of stdout and
	// stderr that a result carries: the Orchestrator reads it, so it costs tokens.
	ExecDefaultOutputBytes = 4 << 10
	ExecMaxOutputBytes     = 32 << 10
	// ExecEventOutputBytes bounds the output tail an exec.event carries.
	ExecEventOutputBytes = 1 << 10
)

// ExecRunPayload asks syred to run Command.
type ExecRunPayload struct {
	// ExecID names the command on this machine; the hub makes it.
	ExecID  string `json:"exec_id"`
	Command string `json:"command"`
	// Dir is where it runs; the home folder when empty.
	Dir string `json:"dir,omitempty"`
	// Shell names the shell (sh, bash, zsh, fish; on Windows pwsh, cmd, bash); the
	// machine's default when empty.
	Shell string `json:"shell,omitempty"`
	// Env is laid over syred's environment (KEY=VALUE; KEY= removes the variable).
	Env []string `json:"env,omitempty"`
	// TimeoutSeconds is the wall-clock limit. Required.
	TimeoutSeconds int `json:"timeout_seconds"`
	// IdleTimeoutSeconds kills the command when it writes nothing for that long; 0 = no
	// idle limit.
	IdleTimeoutSeconds int `json:"idle_timeout_seconds,omitzero"`
	// WaitSeconds is how long syred holds the reply for the command to end. One still
	// running then is answered as running and reported later with exec.event.
	WaitSeconds int `json:"wait_seconds,omitzero"`
	// OutputBytes bounds the tail of each stream in the reply (ExecDefaultOutputBytes
	// when 0, at most ExecMaxOutputBytes).
	OutputBytes int `json:"output_bytes,omitzero"`
	// OriginChatID is the chat that asked; syred returns it in exec.event so the hub
	// needs no record of the command to tell that chat.
	OriginChatID string `json:"origin_chat_id,omitempty"`
}

// ExecRunResult is syred's reply to exec.run and exec.status.
type ExecRunResult struct {
	ExecID     string     `json:"exec_id"`
	Status     ExecStatus `json:"status"`
	ExitCode   *int       `json:"exit_code,omitzero"`
	DurationMS int64      `json:"duration_ms,omitzero"`
	// IdleSeconds is how long a running command has written nothing.
	IdleSeconds int64  `json:"idle_seconds,omitzero"`
	Stdout      string `json:"stdout,omitempty"`
	Stderr      string `json:"stderr,omitempty"`
	// Truncated: a stream was longer than the tail returned.
	Truncated bool   `json:"truncated,omitzero"`
	Error     string `json:"error,omitempty"`
}

// ExecControlPayload names a command for exec.status and exec.cancel.
type ExecControlPayload struct {
	ExecID      string `json:"exec_id"`
	OutputBytes int    `json:"output_bytes,omitzero"`
}

// ExecEventPayload reports the end of a command whose exec.run was answered as running.
// syred spools it: it reaches the hub after a reconnect too.
type ExecEventPayload struct {
	ExecID       string     `json:"exec_id"`
	OriginChatID string     `json:"origin_chat_id,omitempty"`
	Command      string     `json:"command,omitempty"` // clipped, to name it in the pulse
	Status       ExecStatus `json:"status"`
	ExitCode     *int       `json:"exit_code,omitzero"`
	DurationMS   int64      `json:"duration_ms,omitzero"`
	// OutputTail is the end of the command's output (stderr when it failed and wrote
	// any, else stdout), at most ExecEventOutputBytes.
	OutputTail string    `json:"output_tail,omitempty"`
	Error      string    `json:"error,omitempty"`
	EndedAt    time.Time `json:"ended_at,omitzero"`
}
