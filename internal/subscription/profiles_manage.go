package subscription

import (
	"context"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The agent profiles and setup bindings as a person manages them (subscriptionhttp
// serves them). Store errors are returned as they are; a refused request matches
// ErrInvalid.

// Profiles lists the agent profiles.
func (s *Service) Profiles(ctx context.Context) ([]protocol.AgentProfile, error) {
	recs, err := s.st.ListAgentProfiles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, rec := range recs {
		out = append(out, recordToAgentProfile(rec))
	}
	return out, nil
}

// Profile is agent profile id.
func (s *Service) Profile(ctx context.Context, id string) (protocol.AgentProfile, error) {
	rec, err := s.st.GetAgentProfile(ctx, id)
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	return recordToAgentProfile(rec), nil
}

// UpsertAgentProfileRequest is a whole agent profile.
type UpsertAgentProfileRequest struct {
	Name         string                                    `json:"name"`
	DirectivesMD string                                    `json:"directives_md"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

// CreateProfile stores req, its MCP secrets sealed for the new profile's id, and tells
// the browsers.
func (s *Service) CreateProfile(ctx context.Context, req UpsertAgentProfileRequest) (protocol.AgentProfile, error) {
	if strings.TrimSpace(req.Name) == "" {
		return protocol.AgentProfile{}, invalid("name is required")
	}
	prof, skillsJSON, mcpJSON, pluginsJSON := normalizeAgentProfileInputs(req)
	// The id is assigned here because the secrets are sealed for it.
	id := store.NewAgentProfileID()
	sealedSecrets, err := s.sealMCPSecrets(id, req.MCPSecrets)
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	created, err := s.st.CreateAgentProfile(ctx, store.AgentProfileRecord{
		ID:                  id,
		Name:                prof.Name,
		ContentHash:         prof.ContentHash,
		DirectivesMD:        prof.DirectivesMD,
		SkillsJSON:          skillsJSON,
		MCPServersJSON:      mcpJSON,
		MCPSecretsEncrypted: sealedSecrets,
		PluginsJSON:         pluginsJSON,
	})
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	s.broadcastProfilesChanged(ctx)
	return recordToAgentProfile(created), nil
}

// PatchAgentProfileRequest changes the fields of an agent profile that are set; an MCP
// secret set to "" is removed.
type PatchAgentProfileRequest struct {
	Name         *string                                   `json:"name,omitempty"`
	DirectivesMD *string                                   `json:"directives_md,omitempty"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

// merged is the profile cur with the patch's fields that are set.
func (req PatchAgentProfileRequest) merged(cur protocol.AgentProfile) UpsertAgentProfileRequest {
	m := UpsertAgentProfileRequest{
		Name:         cur.Name,
		DirectivesMD: cur.DirectivesMD,
		Skills:       cur.Skills,
		MCPServers:   cur.MCPServers,
		Plugins:      cur.Plugins,
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		m.Name = strings.TrimSpace(*req.Name)
	}
	if req.DirectivesMD != nil {
		m.DirectivesMD = *req.DirectivesMD
	}
	if req.Skills != nil {
		m.Skills = req.Skills
	}
	if req.MCPServers != nil {
		m.MCPServers = req.MCPServers
	}
	if req.Plugins != nil {
		m.Plugins = req.Plugins
	}
	return m
}

// UpdateProfile applies req to agent profile id and tells the browsers.
func (s *Service) UpdateProfile(ctx context.Context, id string, req PatchAgentProfileRequest) (protocol.AgentProfile, error) {
	existing, err := s.st.GetAgentProfile(ctx, id)
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	merged := req.merged(recordToAgentProfile(existing))

	// Merge any new MCP secrets with existing sealed secrets. Secrets that do not open
	// (sealed for another profile, or under another key) stop the update rather than
	// being silently dropped.
	existingSecrets, err := s.OpenMCPSecrets(existing.ID, existing.MCPSecretsEncrypted)
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	if existingSecrets == nil {
		existingSecrets = map[string]string{}
	}
	for k, v := range req.MCPSecrets {
		if strings.TrimSpace(v) == "" {
			delete(existingSecrets, k)
		} else {
			existingSecrets[k] = v
		}
	}
	merged.MCPSecrets = existingSecrets

	prof, skillsJSON, mcpJSON, pluginsJSON := normalizeAgentProfileInputs(merged)
	sealedSecrets, err := s.sealMCPSecrets(existing.ID, existingSecrets)
	if err != nil {
		return protocol.AgentProfile{}, err
	}
	existing.Name = prof.Name
	existing.ContentHash = prof.ContentHash
	existing.DirectivesMD = prof.DirectivesMD
	existing.SkillsJSON = skillsJSON
	existing.MCPServersJSON = mcpJSON
	existing.MCPSecretsEncrypted = sealedSecrets
	existing.PluginsJSON = pluginsJSON
	existing.UpdatedAt = time.Now().UTC()

	if err := s.st.UpdateAgentProfile(ctx, existing); err != nil {
		return protocol.AgentProfile{}, err
	}
	s.broadcastProfilesChanged(ctx)
	return recordToAgentProfile(existing), nil
}

// DeleteProfile deletes agent profile id and tells the browsers.
func (s *Service) DeleteProfile(ctx context.Context, id string) error {
	if err := s.st.DeleteAgentProfile(ctx, id); err != nil {
		return err
	}
	s.broadcastProfilesChanged(ctx)
	return nil
}

// SetupBindings lists the agent setup bindings.
func (s *Service) SetupBindings(ctx context.Context) ([]store.AgentSetupBinding, error) {
	return s.st.ListAgentSetupBindings(ctx)
}

// UpsertAgentSetupRequest binds a scope to a setup mode and profile.
type UpsertAgentSetupRequest struct {
	ScopeType store.SetupScope        `json:"scope_type"`
	ScopeID   string                  `json:"scope_id"`
	SetupMode protocol.AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string                  `json:"profile_id,omitempty"`
}

// UpsertSetupBinding stores req's binding (a global one's id is "default" when unset).
func (s *Service) UpsertSetupBinding(ctx context.Context, req UpsertAgentSetupRequest) (store.AgentSetupBinding, error) {
	req.ScopeType = store.SetupScope(strings.ToLower(strings.TrimSpace(string(req.ScopeType))))
	req.ScopeID = strings.TrimSpace(req.ScopeID)
	if !isValidSetupScope(req.ScopeType) {
		return store.AgentSetupBinding{}, invalid("invalid scope_type: " + string(req.ScopeType))
	}
	if req.ScopeType == store.SetupScopeGlobal && req.ScopeID == "" {
		req.ScopeID = "default"
	}
	if req.ScopeID == "" {
		return store.AgentSetupBinding{}, invalid("scope_id is required")
	}
	if req.SetupMode != "" && !protocol.IsValidAgentSetupMode(string(req.SetupMode)) {
		return store.AgentSetupBinding{}, invalid("invalid setup_mode: " + string(req.SetupMode))
	}
	b := store.AgentSetupBinding{
		ScopeType: req.ScopeType,
		ScopeID:   req.ScopeID,
		SetupMode: req.SetupMode,
		ProfileID: strings.TrimSpace(req.ProfileID),
		UpdatedAt: time.Now().UTC(),
	}
	if err := s.st.UpsertAgentSetupBinding(ctx, b); err != nil {
		return store.AgentSetupBinding{}, err
	}
	return b, nil
}

// DeleteSetupBinding deletes the binding of scope id.
func (s *Service) DeleteSetupBinding(ctx context.Context, scope, id string) error {
	sc := store.SetupScope(strings.ToLower(strings.TrimSpace(scope)))
	id = strings.TrimSpace(id)
	if !isValidSetupScope(sc) || id == "" {
		return invalid("valid scope and id required")
	}
	return s.st.DeleteAgentSetupBinding(ctx, sc, id)
}
