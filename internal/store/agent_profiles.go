package store

import (
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// SetupScope is the level an agent setup binding applies at (AgentSetupBinding.ScopeType;
// Issue > Project > Machine > Global precedence).
type SetupScope string

const (
	SetupScopeGlobal  SetupScope = "global"
	SetupScopeMachine SetupScope = "machine"
	SetupScopeProject SetupScope = "project"
	SetupScopeIssue   SetupScope = "issue"
)

// AgentProfileRecord is the persisted hub representation of a curated Agent Setup bundle.
type AgentProfileRecord struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	ContentHash         string    `json:"content_hash"`
	DirectivesMD        string    `json:"directives_md"`
	SkillsJSON          string    `json:"skills_json"`
	MCPServersJSON      string    `json:"mcp_servers_json"`
	MCPSecretsEncrypted string    `json:"-"` // secrets.Box ciphertext of JSON map[string]string; never serialized
	PluginsJSON         string    `json:"plugins_json"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// NewAgentProfileID is a fresh agent profile id. The id is assigned before the profile's
// MCP secrets are sealed, because the sealed value is bound to it.
func NewAgentProfileID() string { return "prof_" + ids.UUID() }

// AgentSetupBinding is a persisted setup mode / profile assignment at a scope level.
type AgentSetupBinding struct {
	ScopeType SetupScope              `json:"scope_type"`
	ScopeID   string                  `json:"scope_id"`
	SetupMode protocol.AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string                  `json:"profile_id,omitempty"`
	UpdatedAt time.Time               `json:"updated_at"`
}
