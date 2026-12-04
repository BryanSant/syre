package store

import (
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// Agent setup binding scope types (Ticket > Project > Machine > Global precedence).
const (
	SetupScopeGlobal  = "global"
	SetupScopeMachine = "machine"
	SetupScopeProject = "project"
	SetupScopeTicket  = "ticket"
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

// AgentSetupBinding is a persisted setup mode / profile assignment at a scope level.
type AgentSetupBinding struct {
	ScopeType string                  `json:"scope_type"`
	ScopeID   string                  `json:"scope_id"`
	SetupMode protocol.AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string                  `json:"profile_id,omitempty"`
	UpdatedAt time.Time               `json:"updated_at"`
}
