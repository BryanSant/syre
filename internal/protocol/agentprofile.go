package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"strings"
	"time"
)

// AgentSetupMode controls how syred constructs the CLI configuration directory for a run.
type AgentSetupMode string

const (
	// SetupManaged (default) builds a clean, self-contained slot dir containing only
	// Syre's compiled AgentProfile + vaulted auth + workspace pre-trust metadata.
	SetupManaged AgentSetupMode = "managed"
	// SetupLayered seeds the slot dir from an explicit host config allowlist (never
	// session transcripts/caches/DBs) and overlays Syre's AgentProfile + vaulted auth.
	SetupLayered AgentSetupMode = "layered"
	// SetupHostSpecific runs against the host's native CLI config dir directly.
	SetupHostSpecific AgentSetupMode = "host_specific"
)

// IsValidAgentSetupMode reports whether m is one of managed, layered, or host_specific.
func IsValidAgentSetupMode(m string) bool {
	switch AgentSetupMode(strings.ToLower(strings.TrimSpace(m))) {
	case SetupManaged, SetupLayered, SetupHostSpecific:
		return true
	default:
		return false
	}
}

// AgentProfileSkill is one canonical SKILL.md package inside an AgentProfile.
type AgentProfileSkill struct {
	Name            string            `json:"name"`
	Tags            []string          `json:"tags,omitempty"`
	SkillMD         string            `json:"skill_md"`
	SupportingFiles map[string]string `json:"supporting_files,omitempty"`
}

// AgentProfileMCPServer describes one managed MCP server entry inside an AgentProfile.
// Secret values are never stored here; they are sealed separately in mcp_secrets_encrypted
// and only their key names appear in SecretEnvKeys.
type AgentProfileMCPServer struct {
	Transport     string            `json:"transport,omitempty"` // "stdio" (default) | "http" | "sse"
	Command       string            `json:"command,omitempty"`
	Args          []string          `json:"args,omitempty"`
	URL           string            `json:"url,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	SecretEnvKeys []string          `json:"secret_env_keys,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
}

// AgentProfilePlugin is one provider-specific plugin/extension entry.
type AgentProfilePlugin struct {
	ID     string         `json:"id"`
	Source string         `json:"source,omitempty"`
	Config map[string]any `json:"config,omitempty"`
}

// AgentProfile is the browser/API-safe canonical representation of a curated Agent Setup bundle.
type AgentProfile struct {
	ID           string                           `json:"id"`
	Name         string                           `json:"name"`
	ContentHash  string                           `json:"content_hash"`
	DirectivesMD string                           `json:"directives_md"`
	Skills       []AgentProfileSkill              `json:"skills"`
	MCPServers   map[string]AgentProfileMCPServer `json:"mcp_servers"`
	Plugins      map[string][]AgentProfilePlugin  `json:"plugins"` // keyed by provider id
	CreatedAt    time.Time                        `json:"created_at"`
	UpdatedAt    time.Time                        `json:"updated_at"`
}

// ComputeContentHash returns a deterministic SHA-256 hex digest of the canonical profile content.
func (p *AgentProfile) ComputeContentHash() string {
	canonical := struct {
		DirectivesMD string                           `json:"directives_md"`
		Skills       []AgentProfileSkill              `json:"skills"`
		MCPServers   map[string]AgentProfileMCPServer `json:"mcp_servers"`
		Plugins      map[string][]AgentProfilePlugin  `json:"plugins"`
	}{
		DirectivesMD: p.DirectivesMD,
		Skills:       p.Skills,
		MCPServers:   p.MCPServers,
		Plugins:      p.Plugins,
	}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AgentSetupSpec is attached by the hub to TaskStartPayload and AgentChatOpen so syred
// compiles and materializes the resolved Agent Setup into the worker slot.
type AgentSetupSpec struct {
	Mode        AgentSetupMode    `json:"mode"`
	ProfileID   string            `json:"profile_id,omitempty"`
	ContentHash string            `json:"content_hash,omitempty"`
	Profile     *AgentProfile     `json:"profile,omitempty"`
	TicketTags  []string          `json:"ticket_tags,omitempty"`
	MCPSecrets  map[string]string `json:"mcp_secrets,omitempty"` // "<server>:<envKey>" -> secret value (never logged)
}

// AgentSetupBinding records an agent_setup_mode / agent_profile_id binding for a scope.
type AgentSetupBinding struct {
	ScopeType string         `json:"scope_type"` // "global" | "machine" | "project" | "ticket"
	ScopeID   string         `json:"scope_id"`
	SetupMode AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string         `json:"profile_id,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}
