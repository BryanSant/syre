package protocol

// Coding-agent CLI install messages (hub <-> worker): the Add Agent wizard installs an
// agent's CLI on a machine that doesn't have it.
const (
	// MsgWorkerAgentInstall (hub -> worker) asks a worker to install one coding agent's
	// CLI (an AgentCLI) with its official installer.
	MsgWorkerAgentInstall = "worker.agent_install"
	// MsgWorkerAgentInstallStatus (worker -> hub) reports progress or the outcome of an
	// install.
	MsgWorkerAgentInstallStatus = "worker.agent_install.status"
	// MsgWorkerAgents (worker -> hub) is the machine's agents after they change while it
	// is connected (an install): its hello's agents.
	MsgWorkerAgents = "worker.agents"
)

// AgentInstallState is the lifecycle state of an agent CLI install on a worker.
type AgentInstallState string

const (
	AgentInstallInstalling AgentInstallState = "installing"
	// AgentInstallInstalled: the CLI is installed now and answers --version.
	AgentInstallInstalled AgentInstallState = "installed"
	// AgentInstallPresent: the CLI was already installed; nothing was run.
	AgentInstallPresent AgentInstallState = "present"
	AgentInstallFailed  AgentInstallState = "failed"
	// AgentInstallUnsupported: Syre has no installer it can run for the agent on this
	// machine (Error says why and what to do).
	AgentInstallUnsupported AgentInstallState = "unsupported"
)

// Done reports whether s ends the install.
func (s AgentInstallState) Done() bool {
	switch s {
	case AgentInstallInstalled, AgentInstallPresent, AgentInstallFailed, AgentInstallUnsupported:
		return true
	case AgentInstallInstalling:
		return false
	}
	return false
}

// WorkerAgentInstall asks a worker to install a coding agent's CLI.
type WorkerAgentInstall struct {
	Agent AgentCLI `json:"agent"`
}

// WorkerAgentInstallStatus reports the progress or outcome of one agent CLI install.
// Version is the installed CLI's version; Method how it was installed (the agent's
// official installer, or its npm package).
type WorkerAgentInstallStatus struct {
	Agent   AgentCLI          `json:"agent"`
	State   AgentInstallState `json:"state"`
	Version string            `json:"version,omitempty"`
	Method  AgentUpdateMethod `json:"method,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// WorkerAgents is a worker's installed agents (its hello's agents), sent when they change
// while it is connected. Its chat agents don't change: syred runs a chat engine for every
// agent it knows, installed or not.
type WorkerAgents struct {
	Agents []string `json:"agents"`
}
