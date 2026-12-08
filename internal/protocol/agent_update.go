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
	AgentUpdateChecking AgentUpdateState = "checking"
	AgentUpdateUpdating AgentUpdateState = "updating"
	AgentUpdateUpdated  AgentUpdateState = "updated"
	AgentUpdateUpToDate AgentUpdateState = "up_to_date"
	// AgentUpdateBusy: a session or process of the agent runs on the machine, so nothing
	// was changed; the hub asks again later.
	AgentUpdateBusy        AgentUpdateState = "busy"
	AgentUpdateFailed      AgentUpdateState = "failed"
	AgentUpdateUnsupported AgentUpdateState = "unsupported"
)

// AgentUpdateMethod is how a machine upgrades an agent CLI: always through the installer
// that owns the installed binary.
type AgentUpdateMethod string

const (
	AgentUpdateNPM      AgentUpdateMethod = "npm"
	AgentUpdatePNPM     AgentUpdateMethod = "pnpm"
	AgentUpdateBun      AgentUpdateMethod = "bun"
	AgentUpdateHomebrew AgentUpdateMethod = "homebrew"
	AgentUpdateMise     AgentUpdateMethod = "mise"
	// AgentUpdateNative is the CLI's own update command (claude update, agy update).
	AgentUpdateNative AgentUpdateMethod = "native"
)

// WorkerAgentUpdate asks a worker to upgrade a single coding agent CLI.
// The worker runs it only while nothing on the machine runs that agent, and never stops
// a session for it.
type WorkerAgentUpdate struct {
	Agent string `json:"agent"`
}

// WorkerAgentUpdateStatus reports the outcome or progress of one agent CLI upgrade.
type WorkerAgentUpdateStatus struct {
	Agent      string            `json:"agent"`
	State      AgentUpdateState  `json:"state"`
	OldVersion string            `json:"old_version,omitempty"`
	NewVersion string            `json:"new_version,omitempty"`
	Method     AgentUpdateMethod `json:"method,omitempty"`
	Error      string            `json:"error,omitempty"`
}
