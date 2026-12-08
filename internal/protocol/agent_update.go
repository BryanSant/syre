package protocol

import (
	"fmt"
	"regexp"
	"strings"
)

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
	// AgentUpdateChecking: the machine took the request and is working out what to do.
	AgentUpdateChecking AgentUpdateState = "checking"
	AgentUpdateUpdating AgentUpdateState = "updating"
	AgentUpdateUpdated  AgentUpdateState = "updated"
	AgentUpdateUpToDate AgentUpdateState = "up_to_date"
	// AgentUpdatePinned: the agent is at the version its pin names (installed now, or
	// already there).
	AgentUpdatePinned AgentUpdateState = "pinned"
	// AgentUpdateBusy: a session or process of the agent runs on the machine, so nothing
	// was changed; the hub asks again later.
	AgentUpdateBusy   AgentUpdateState = "busy"
	AgentUpdateFailed AgentUpdateState = "failed"
	// AgentUpdateRolledBack: the new version failed its health check, so the machine
	// restored the last known good one (OldVersion); the hub pins the agent to it there.
	AgentUpdateRolledBack  AgentUpdateState = "rolled_back"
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
	// AgentUpdateInstaller is the agent's official install script, for an install whose
	// CLI has no update command (or none that installs a given version).
	AgentUpdateInstaller AgentUpdateMethod = "installer"
)

// WorkerAgentUpdate asks a worker to upgrade a single coding agent CLI.
// The worker runs it only while nothing on the machine runs that agent, and never stops
// a session for it.
type WorkerAgentUpdate struct {
	Agent AgentCLI `json:"agent"`
	// Version, when set, is the version the agent is pinned to: the worker installs
	// exactly it (or says it can't) instead of the latest release.
	Version string `json:"version,omitempty"`
}

// WorkerAgentUpdateStatus reports the outcome or progress of one agent CLI upgrade.
// For rolled_back, OldVersion is the last known good version restored and NewVersion
// the one that failed.
type WorkerAgentUpdateStatus struct {
	Agent      AgentCLI          `json:"agent"`
	State      AgentUpdateState  `json:"state"`
	OldVersion string            `json:"old_version,omitempty"`
	NewVersion string            `json:"new_version,omitempty"`
	Method     AgentUpdateMethod `json:"method,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// AgentPins pins agents' CLIs: a pinned agent is never updated to the latest release. The
// value "" holds whatever version is installed; a version holds exactly that version
// (the machine installs it when the agent can install a given version). The fleet-wide
// pins are a hub setting, a machine's are in its MachinePolicy, and a machine's pin of
// an agent replaces the fleet's.
type AgentPins map[AgentCLI]string

// pinVersionRe is a version a pin may name: what CLIs print (1.2.3, 0.73.0-beta.1,
// 2.1.0+build), never anything a shell or an installer would read as more.
var pinVersionRe = regexp.MustCompile(`^v?[0-9][0-9A-Za-z.+_-]{0,63}$`)

// ValidPinVersion reports whether v may be a pin's version ("" holds the installed one).
func ValidPinVersion(v string) bool { return v == "" || pinVersionRe.MatchString(v) }

// Validate refuses an agent Syre doesn't update or a version that isn't one.
func (p AgentPins) Validate() error {
	for a, v := range p {
		if !a.Valid() {
			return fmt.Errorf("%q is not an agent Syre updates", a)
		}
		if !ValidPinVersion(v) {
			return fmt.Errorf("%s: %q is not a version", a, v)
		}
	}
	return nil
}

// Over is p with machine's pins replacing p's (a machine's pin wins over the fleet's).
func (p AgentPins) Over(machine AgentPins) AgentPins {
	out := make(AgentPins, len(p)+len(machine))
	for a, v := range p {
		out[a] = v
	}
	for a, v := range machine {
		out[a] = v
	}
	return out
}

// SameVersion reports whether two version strings name the same release ("v1.2.3" is
// "1.2.3"). An empty one matches nothing.
func SameVersion(a, b string) bool {
	a, b = strings.TrimPrefix(strings.TrimSpace(a), "v"), strings.TrimPrefix(strings.TrimSpace(b), "v")
	return a != "" && a == b
}
