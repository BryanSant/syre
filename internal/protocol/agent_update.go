package protocol

// Coding-agent CLI update messages (hub <-> worker).
const (
	// MsgWorkerAgentUpdate (hub -> worker) asks a worker to upgrade one installed coding
	// agent CLI (claude, codex, copilot, grok, agy, muse).
	MsgWorkerAgentUpdate = "worker.agent_update"
	// MsgWorkerAgentUpdateStatus (worker -> hub) reports progress or completion of an
	// agent CLI upgrade on the worker.
	MsgWorkerAgentUpdateStatus = "worker.agent_update.status"
)

// AgentUpdateState is the lifecycle state of a coding-agent CLI update on a worker.
type AgentUpdateState string

const (
	AgentUpdateChecking    AgentUpdateState = "checking"
	AgentUpdateUpdating    AgentUpdateState = "updating"
	AgentUpdateUpdated     AgentUpdateState = "updated"
	AgentUpdateUpToDate    AgentUpdateState = "up_to_date"
	AgentUpdateFailed      AgentUpdateState = "failed"
	AgentUpdateUnsupported AgentUpdateState = "unsupported"
)

// WorkerAgentUpdate asks a worker to upgrade a single coding agent CLI.
type WorkerAgentUpdate struct {
	Agent        string `json:"agent"`
	Force        bool   `json:"force,omitempty"`
	GraceSeconds int    `json:"grace_seconds,omitempty"`
}

// WorkerAgentUpdateStatus reports the outcome or progress of one agent CLI upgrade.
type WorkerAgentUpdateStatus struct {
	Agent      string           `json:"agent"`
	State      AgentUpdateState `json:"state"`
	OldVersion string           `json:"old_version,omitempty"`
	NewVersion string           `json:"new_version,omitempty"`
	Method     string           `json:"method,omitempty"`
	Error      string           `json:"error,omitempty"`
}
