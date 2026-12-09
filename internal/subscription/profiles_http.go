package subscription

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The agent profiles' and setup bindings' REST API (/api/agent-profiles,
// /api/agent-setup). The controller mounts these handlers behind browser auth.

// HandleListProfiles serves GET /api/agent-profiles.
func (s *Service) HandleListProfiles(w http.ResponseWriter, r *http.Request) {
	recs, err := s.st.ListAgentProfiles(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, rec := range recs {
		out = append(out, recordToAgentProfile(rec))
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

// HandleGetProfile serves GET /api/agent-profiles/{id}.
func (s *Service) HandleGetProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, err := s.st.GetAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, recordToAgentProfile(rec))
}

type upsertAgentProfileRequest struct {
	Name         string                                    `json:"name"`
	DirectivesMD string                                    `json:"directives_md"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

// HandleCreateProfile serves POST /api/agent-profiles.
func (s *Service) HandleCreateProfile(w http.ResponseWriter, r *http.Request) {
	var req upsertAgentProfileRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	prof, skillsJSON, mcpJSON, pluginsJSON := normalizeAgentProfileInputs(req)
	// The id is assigned here because the secrets are sealed for it.
	id := store.NewAgentProfileID()
	sealedSecrets, err := s.sealMCPSecrets(id, req.MCPSecrets)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	created, err := s.st.CreateAgentProfile(r.Context(), store.AgentProfileRecord{
		ID:                  id,
		Name:                prof.Name,
		ContentHash:         prof.ContentHash,
		DirectivesMD:        prof.DirectivesMD,
		SkillsJSON:          skillsJSON,
		MCPServersJSON:      mcpJSON,
		MCPSecretsEncrypted: sealedSecrets,
		PluginsJSON:         pluginsJSON,
	})
	if errors.Is(err, store.ErrConflict) {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broadcastProfilesChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusCreated, recordToAgentProfile(created))
}

type patchAgentProfileRequest struct {
	Name         *string                                   `json:"name,omitempty"`
	DirectivesMD *string                                   `json:"directives_md,omitempty"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

// merged is the profile cur with the patch's fields that are set.
func (req patchAgentProfileRequest) merged(cur protocol.AgentProfile) upsertAgentProfileRequest {
	m := upsertAgentProfileRequest{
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

// HandleUpdateProfile serves PATCH /api/agent-profiles/{id}.
func (s *Service) HandleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.st.GetAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var req patchAgentProfileRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	merged := req.merged(recordToAgentProfile(existing))

	// Merge any new MCP secrets with existing sealed secrets. Secrets that do not open
	// (sealed for another profile, or under another key) stop the update rather than
	// being silently dropped.
	existingSecrets, err := s.OpenMCPSecrets(existing.ID, existing.MCPSecretsEncrypted)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	existing.Name = prof.Name
	existing.ContentHash = prof.ContentHash
	existing.DirectivesMD = prof.DirectivesMD
	existing.SkillsJSON = skillsJSON
	existing.MCPServersJSON = mcpJSON
	existing.MCPSecretsEncrypted = sealedSecrets
	existing.PluginsJSON = pluginsJSON
	existing.UpdatedAt = time.Now().UTC()

	if err := s.st.UpdateAgentProfile(r.Context(), existing); err != nil {
		if errors.Is(err, store.ErrConflict) {
			hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broadcastProfilesChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, recordToAgentProfile(existing))
}

// HandleDeleteProfile serves DELETE /api/agent-profiles/{id}.
func (s *Service) HandleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.st.DeleteAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broadcastProfilesChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// HandleListSetupBindings serves GET /api/agent-setup.
func (s *Service) HandleListSetupBindings(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListAgentSetupBindings(r.Context())
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"bindings": list})
}

type upsertAgentSetupRequest struct {
	ScopeType store.SetupScope        `json:"scope_type"`
	ScopeID   string                  `json:"scope_id"`
	SetupMode protocol.AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string                  `json:"profile_id,omitempty"`
}

// HandleUpsertSetupBinding serves PUT /api/agent-setup.
func (s *Service) HandleUpsertSetupBinding(w http.ResponseWriter, r *http.Request) {
	var req upsertAgentSetupRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.ScopeType = store.SetupScope(strings.ToLower(strings.TrimSpace(string(req.ScopeType))))
	req.ScopeID = strings.TrimSpace(req.ScopeID)
	if !isValidSetupScope(req.ScopeType) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid scope_type: " + string(req.ScopeType)})
		return
	}
	if req.ScopeType == store.SetupScopeGlobal && req.ScopeID == "" {
		req.ScopeID = "default"
	}
	if req.ScopeID == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "scope_id is required"})
		return
	}
	if req.SetupMode != "" && !protocol.IsValidAgentSetupMode(string(req.SetupMode)) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid setup_mode: " + string(req.SetupMode)})
		return
	}
	b := store.AgentSetupBinding{
		ScopeType: req.ScopeType,
		ScopeID:   req.ScopeID,
		SetupMode: req.SetupMode,
		ProfileID: strings.TrimSpace(req.ProfileID),
		UpdatedAt: time.Now().UTC(),
	}
	if err := s.st.UpsertAgentSetupBinding(r.Context(), b); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, b)
}

// HandleDeleteSetupBinding serves DELETE /api/agent-setup/{scope}/{id}.
func (s *Service) HandleDeleteSetupBinding(w http.ResponseWriter, r *http.Request) {
	scope := store.SetupScope(strings.ToLower(strings.TrimSpace(r.PathValue("scope"))))
	id := strings.TrimSpace(r.PathValue("id"))
	if !isValidSetupScope(scope) || id == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "valid scope and id required"})
		return
	}
	if err := s.st.DeleteAgentSetupBinding(r.Context(), scope, id); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
