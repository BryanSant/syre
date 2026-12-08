package protocol

import "strings"

// Coding-agent CLI update messages (hub <-> worker).
const (
	// MsgWorkerAgentUpdate (hub -> worker) asks a worker to upgrade one installed coding
	// agent CLI (an AgentCLI).
	MsgWorkerAgentUpdate = "worker.agent_update"
	// MsgWorkerAgentUpdateStatus (worker -> hub) reports progress or completion of an
	// agent CLI upgrade on the worker.
	MsgWorkerAgentUpdateStatus = "worker.agent_update.status"
)

// AgentCLI is a coding agent whose CLI Syre keeps current on its machines. An agent not
// listed here (mock, shell, an unknown name) is never updated.
type AgentCLI string

const (
	AgentCLIClaude   AgentCLI = "claude"
	AgentCLICodex    AgentCLI = "codex"
	AgentCLICopilot  AgentCLI = "copilot"
	AgentCLIGrok     AgentCLI = "grok"
	AgentCLIAgy      AgentCLI = "agy"
	AgentCLIMuse     AgentCLI = "muse"
	AgentCLIOpenCode AgentCLI = "opencode"
	AgentCLIKiro     AgentCLI = "kiro"
	AgentCLIPi       AgentCLI = "pi"
)

// AgentCLIs are the agents Syre updates, in the order the UI lists them.
var AgentCLIs = []AgentCLI{
	AgentCLIClaude, AgentCLICodex, AgentCLICopilot, AgentCLIGrok, AgentCLIAgy,
	AgentCLIMuse, AgentCLIOpenCode, AgentCLIKiro, AgentCLIPi,
}

// Valid reports whether a is one of AgentCLIs.
func (a AgentCLI) Valid() bool {
	switch a {
	case AgentCLIClaude, AgentCLICodex, AgentCLICopilot, AgentCLIGrok, AgentCLIAgy,
		AgentCLIMuse, AgentCLIOpenCode, AgentCLIKiro, AgentCLIPi:
		return true
	}
	return false
}

// ParseAgentCLI reads an agent name as a machine reports it (any case, spaces trimmed).
func ParseAgentCLI(name string) (AgentCLI, bool) {
	a := AgentCLI(strings.ToLower(strings.TrimSpace(name)))
	return a, a.Valid()
}

// AgentUpdateState is the lifecycle state of a coding-agent CLI update on a worker.
type AgentUpdateState string

const (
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
	Agent AgentCLI `json:"agent"`
}

// WorkerAgentUpdateStatus reports the outcome or progress of one agent CLI upgrade.
type WorkerAgentUpdateStatus struct {
	Agent      AgentCLI          `json:"agent"`
	State      AgentUpdateState  `json:"state"`
	OldVersion string            `json:"old_version,omitempty"`
	NewVersion string            `json:"new_version,omitempty"`
	Method     AgentUpdateMethod `json:"method,omitempty"`
	Error      string            `json:"error,omitempty"`
}
