package protocol

// Tier 1 deterministic remote execution (fleet_exec) protocol messages between the hub
// and syred. Every command MUST declare either a strict hard timeout (TimeoutSeconds) or
// a liveness/check-in supervision interval (CheckIntervalSeconds) so dangling shells can
// never survive unattended across the fleet.
const (
	MsgExecRun             = "exec.run"
	MsgExecRunResult       = "exec.run.result"
	MsgExecCancel          = "exec.cancel"
	MsgExecCancelResult    = "exec.cancel.result"
	MsgExecKeepalive       = "exec.keepalive"
	MsgExecKeepaliveResult = "exec.keepalive.result"
	MsgExecStatus          = "exec.status"
	MsgExecStatusResult    = "exec.status.result"
	MsgExecEvent           = "exec.event"
)

// ExecStatus is the lifecycle state of a fleet_exec command on a worker.
type ExecStatus string

const (
	ExecStatusRunning    ExecStatus = "running"
	ExecStatusCompleted  ExecStatus = "completed"
	ExecStatusFailed     ExecStatus = "failed"
	ExecStatusTimedOut   ExecStatus = "timed_out"
	ExecStatusHungKilled ExecStatus = "hung_killed"
	ExecStatusCanceled   ExecStatus = "canceled"
	ExecStatusRejected   ExecStatus = "rejected"
)

// ExecStatuses lists every valid ExecStatus.
var ExecStatuses = []ExecStatus{
	ExecStatusRunning, ExecStatusCompleted, ExecStatusFailed,
	ExecStatusTimedOut, ExecStatusHungKilled, ExecStatusCanceled, ExecStatusRejected,
}

// ExecCheckMode selects how a long-running supervised command is checked on each interval.
type ExecCheckMode string

const (
	// ExecCheckLocal checks output progress locally on syred every CheckIntervalSeconds
	// and kills the entire process tree after MaxSilentIntervals consecutive silent intervals.
	ExecCheckLocal ExecCheckMode = "local"
	// ExecCheckOrchestrator sends an exec.event check-in to the hub every CheckIntervalSeconds
	// and arms a dead-man's switch (CheckinGraceSeconds): if the Orchestrator does not send
	// exec.keepalive before the grace expires, syred kills the entire process tree.
	ExecCheckOrchestrator ExecCheckMode = "orchestrator"
)

// ExecCheckModes lists every valid ExecCheckMode.
var ExecCheckModes = []ExecCheckMode{
	ExecCheckLocal, ExecCheckOrchestrator,
}

// ExecEventKind classifies an asynchronous exec.event notification from syred to the hub.
type ExecEventKind string

const (
	ExecEventCheckin  ExecEventKind = "checkin"
	ExecEventFinished ExecEventKind = "finished"
)

// ExecRunPayload asks syred to execute a shell command with mandatory timeout or
// interval supervision.
type ExecRunPayload struct {
	ExecID  string   `json:"exec_id"`
	Command string   `json:"command"`
	Dir     string   `json:"dir,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Env     []string `json:"env,omitempty"`
	// TimeoutSeconds is a strict wall-clock ceiling. Required unless CheckIntervalSeconds > 0.
	TimeoutSeconds int `json:"timeout_seconds,omitzero"`
	// CheckIntervalSeconds enables long-running supervised mode (async). Required unless
	// TimeoutSeconds > 0. May be combined with TimeoutSeconds as an overall ceiling.
	CheckIntervalSeconds int           `json:"check_interval_seconds,omitzero"`
	MaxSilentIntervals   int           `json:"max_silent_intervals,omitzero"`
	CheckMode            ExecCheckMode `json:"check_mode,omitempty"`
	// CheckinGraceSeconds is the dead-man's switch window for ExecCheckOrchestrator after
	// each check-in is emitted. If no keepalive arrives in time, syred kills the process tree.
	CheckinGraceSeconds int `json:"checkin_grace_seconds,omitzero"`
}

// ExecRunResult is syred's reply to MsgExecRun (or MsgExecStatus).
type ExecRunResult struct {
	ExecID               string     `json:"exec_id"`
	Status               ExecStatus `json:"status"`
	ExitCode             *int       `json:"exit_code,omitzero"`
	DurationMS           int64      `json:"duration_ms,omitzero"`
	LastOutputAgeSeconds int64      `json:"last_output_age_seconds,omitzero"`
	StdoutTail           string     `json:"stdout_tail,omitempty"`
	StderrTail           string     `json:"stderr_tail,omitempty"`
	Truncated            bool       `json:"truncated,omitzero"`
	Error                string     `json:"error,omitempty"`
}

// ExecControlPayload targets an active supervised exec by ExecID (cancel, keepalive, status).
type ExecControlPayload struct {
	ExecID string `json:"exec_id"`
	// ExtendSeconds optionally overrides the next check-in grace window on keepalive.
	ExtendSeconds int `json:"extend_seconds,omitzero"`
}

// ExecControlResult is syred's reply to cancel / keepalive.
type ExecControlResult struct {
	ExecID string     `json:"exec_id"`
	OK     bool       `json:"ok"`
	Status ExecStatus `json:"status,omitempty"`
	Error  string     `json:"error,omitempty"`
}

// ExecEventPayload is sent from syred to the hub for supervised long-running executions
// (periodic check-ins and terminal completion/kill notifications).
type ExecEventPayload struct {
	ExecID               string        `json:"exec_id"`
	Kind                 ExecEventKind `json:"kind"`
	Status               ExecStatus    `json:"status"`
	ExitCode             *int          `json:"exit_code,omitzero"`
	ElapsedSeconds       int64         `json:"elapsed_seconds,omitzero"`
	LastOutputAgeSeconds int64         `json:"last_output_age_seconds,omitzero"`
	SilentIntervals      int           `json:"silent_intervals,omitzero"`
	OutputTail           string        `json:"output_tail,omitempty"`
	Error                string        `json:"error,omitempty"`
}
