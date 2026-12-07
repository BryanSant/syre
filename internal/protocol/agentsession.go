package protocol

// Moving an agent's own session to another machine with its chat (a machine switch,
// docs/design/agent-chat.md "Switching machines"). The agents that resume from a file
// their CLI keeps (claude, codex, the mock engine) keep the conversation:
//
//  1. agent.session.export (hub → the machine the chat ran on): put the agent's session
//     file into the hub's blob store (blob.put scoped to OpID) and answer with its digest
//     and its path relative to the agent's config folder;
//  2. agent.session.import (hub → the new machine): download it (scoped to OpID) and put
//     it where the agent there looks for that session when the chat works in Cwd.
//
// Both are answered with the same envelope id (.result). The chat then opens on the new
// machine with the same agent session id.
const (
	MsgAgentSessionExport       = "agent.session.export"
	MsgAgentSessionExportResult = "agent.session.export.result"
	MsgAgentSessionImport       = "agent.session.import"
	MsgAgentSessionImportResult = "agent.session.import.result"
)

// AgentSessionExport asks for chat ChatID's agent session file. HostSpecific: the
// account keeps its files in the user's own config folder, not the chat's slot.
type AgentSessionExport struct {
	OpID         string `json:"op_id"`
	ChatID       string `json:"chat_id"`
	Agent        string `json:"agent"`
	SessionID    string `json:"session_id"`
	HostSpecific bool   `json:"host_specific,omitzero"`
}

// AgentSessionFile is an agent session file in the hub's blob store: Rel is its path
// relative to the agent's config folder.
type AgentSessionFile struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	Rel    string `json:"rel"`
}

// AgentSessionExportResult is the file, or why there is none (Missing: the agent keeps no
// file for the session there; Unsupported: the agent resumes from no file).
type AgentSessionExportResult struct {
	OK          bool              `json:"ok"`
	File        *AgentSessionFile `json:"file,omitzero"`
	Missing     bool              `json:"missing,omitzero"`
	Unsupported bool              `json:"unsupported,omitzero"`
	Error       string            `json:"error,omitempty"`
}

// AgentSessionImport puts an exported session file in place for chat ChatID working in
// Cwd.
type AgentSessionImport struct {
	OpID         string           `json:"op_id"`
	ChatID       string           `json:"chat_id"`
	Agent        string           `json:"agent"`
	SessionID    string           `json:"session_id"`
	Cwd          string           `json:"cwd"`
	HostSpecific bool             `json:"host_specific,omitzero"`
	File         AgentSessionFile `json:"file"`
}

// AgentSessionImportResult says where the file went.
type AgentSessionImportResult struct {
	OK    bool   `json:"ok"`
	Path  string `json:"path,omitempty"`
	Error string `json:"error,omitempty"`
}
