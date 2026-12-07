package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

func isValidSetupScope(scope store.SetupScope) bool {
	switch scope {
	case store.SetupScopeGlobal, store.SetupScopeMachine, store.SetupScopeProject, store.SetupScopeIssue:
		return true
	default:
		return false
	}
}

func recordToAgentProfile(r store.AgentProfileRecord) protocol.AgentProfile {
	p := protocol.AgentProfile{
		ID:           r.ID,
		Name:         r.Name,
		ContentHash:  r.ContentHash,
		DirectivesMD: r.DirectivesMD,
		Skills:       []protocol.AgentProfileSkill{},
		MCPServers:   map[string]protocol.AgentProfileMCPServer{},
		Plugins:      map[string][]protocol.AgentProfilePlugin{},
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
	}
	if strings.TrimSpace(r.SkillsJSON) != "" {
		_ = json.Unmarshal([]byte(r.SkillsJSON), &p.Skills)
	}
	if strings.TrimSpace(r.MCPServersJSON) != "" {
		_ = json.Unmarshal([]byte(r.MCPServersJSON), &p.MCPServers)
	}
	if strings.TrimSpace(r.PluginsJSON) != "" {
		_ = json.Unmarshal([]byte(r.PluginsJSON), &p.Plugins)
	}
	return p
}

// sealMCPSecrets seals an agent profile's MCP secrets for profile id: the sealed value
// opens only as that profile's mcp_secrets_encrypted.
func (h *Hub) sealMCPSecrets(id string, secretsMap map[string]string) (string, error) {
	if len(secretsMap) == 0 {
		return "", nil
	}
	if h == nil || h.secretBox == nil {
		return "", errors.New("secret box not initialized")
	}
	raw, err := json.Marshal(secretsMap)
	if err != nil {
		return "", fmt.Errorf("marshal mcp secrets: %w", err)
	}
	return h.secretBox.Seal(secrets.AgentProfileMCPSecrets(id), string(raw))
}

// openMCPSecrets opens agent profile id's sealed MCP secrets.
func (h *Hub) openMCPSecrets(id, enc string) (map[string]string, error) {
	if strings.TrimSpace(enc) == "" {
		return nil, nil
	}
	if h == nil || h.secretBox == nil {
		return nil, errors.New("secret box not initialized")
	}
	pt, err := h.secretBox.Open(secrets.AgentProfileMCPSecrets(id), enc)
	if err != nil {
		return nil, fmt.Errorf("open the MCP secrets of agent profile %s: %w", id, err)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(pt), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *Hub) broadcastAgentProfilesChanged(ctx context.Context) {
	if h == nil || h.store == nil {
		return
	}
	recs, err := h.store.ListAgentProfiles(ctx)
	if err != nil {
		return
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, r := range recs {
		out = append(out, recordToAgentProfile(r))
	}
	h.broadcastFleetUpdate(protocol.FleetKindAgentProfiles, out)
}

func (s *Server) registerAgentProfileRoutes() {
	s.mux.Handle("GET /api/agent-profiles", s.requireBrowserAuth(s.handleListAgentProfiles))
	s.mux.Handle("POST /api/agent-profiles", s.requireBrowserAuth(s.handleCreateAgentProfile))
	s.mux.Handle("GET /api/agent-profiles/{id}", s.requireBrowserAuth(s.handleGetAgentProfile))
	s.mux.Handle("PATCH /api/agent-profiles/{id}", s.requireBrowserAuth(s.handleUpdateAgentProfile))
	s.mux.Handle("DELETE /api/agent-profiles/{id}", s.requireBrowserAuth(s.handleDeleteAgentProfile))
	s.mux.Handle("GET /api/agent-setup", s.requireBrowserAuth(s.handleListAgentSetupBindings))
	s.mux.Handle("PUT /api/agent-setup", s.requireBrowserAuth(s.handleUpsertAgentSetupBinding))
	s.mux.Handle("DELETE /api/agent-setup/{scope}/{id}", s.requireBrowserAuth(s.handleDeleteAgentSetupBinding))
}

func (s *Server) handleListAgentProfiles(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.ListAgentProfiles(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, rec := range recs {
		out = append(out, recordToAgentProfile(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

func (s *Server) handleGetAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, err := s.store.GetAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, recordToAgentProfile(rec))
}

type upsertAgentProfileRequest struct {
	Name         string                                    `json:"name"`
	DirectivesMD string                                    `json:"directives_md"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

func normalizeAgentProfileInputs(req upsertAgentProfileRequest) (protocol.AgentProfile, string, string, string) {
	if req.Skills == nil {
		req.Skills = []protocol.AgentProfileSkill{}
	}
	if req.MCPServers == nil {
		req.MCPServers = map[string]protocol.AgentProfileMCPServer{}
	}
	if req.Plugins == nil {
		req.Plugins = map[string][]protocol.AgentProfilePlugin{}
	}
	// Populate SecretEnvKeys on each MCP server from MCPSecrets ("<server>:<key>").
	for key := range req.MCPSecrets {
		srvName, envKey, ok := strings.Cut(key, ":")
		if !ok || srvName == "" || envKey == "" {
			continue
		}
		if srv, exists := req.MCPServers[srvName]; exists {
			if !slices.Contains(srv.SecretEnvKeys, envKey) {
				srv.SecretEnvKeys = append(srv.SecretEnvKeys, envKey)
				slices.Sort(srv.SecretEnvKeys)
				req.MCPServers[srvName] = srv
			}
		}
	}
	prof := protocol.AgentProfile{
		Name:         strings.TrimSpace(req.Name),
		DirectivesMD: req.DirectivesMD,
		Skills:       req.Skills,
		MCPServers:   req.MCPServers,
		Plugins:      req.Plugins,
	}
	prof.ContentHash = prof.ComputeContentHash()
	skillsB, _ := json.Marshal(prof.Skills)
	mcpB, _ := json.Marshal(prof.MCPServers)
	plugB, _ := json.Marshal(prof.Plugins)
	return prof, string(skillsB), string(mcpB), string(plugB)
}

func (s *Server) handleCreateAgentProfile(w http.ResponseWriter, r *http.Request) {
	var req upsertAgentProfileRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	prof, skillsJSON, mcpJSON, pluginsJSON := normalizeAgentProfileInputs(req)
	// The id is assigned here because the secrets are sealed for it.
	id := store.NewAgentProfileID()
	sealedSecrets, err := s.hub.sealMCPSecrets(id, req.MCPSecrets)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	created, err := s.store.CreateAgentProfile(r.Context(), store.AgentProfileRecord{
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
	writeJSON(w, http.StatusCreated, recordToAgentProfile(created))
}

type patchAgentProfileRequest struct {
	Name         *string                                   `json:"name,omitempty"`
	DirectivesMD *string                                   `json:"directives_md,omitempty"`
	Skills       []protocol.AgentProfileSkill              `json:"skills,omitempty"`
	MCPServers   map[string]protocol.AgentProfileMCPServer `json:"mcp_servers,omitempty"`
	MCPSecrets   map[string]string                         `json:"mcp_secrets,omitempty"`
	Plugins      map[string][]protocol.AgentProfilePlugin  `json:"plugins,omitempty"`
}

func (s *Server) handleUpdateAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.store.GetAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var req patchAgentProfileRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	cur := recordToAgentProfile(existing)
	merged := upsertAgentProfileRequest{
		Name:         cur.Name,
		DirectivesMD: cur.DirectivesMD,
		Skills:       cur.Skills,
		MCPServers:   cur.MCPServers,
		Plugins:      cur.Plugins,
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		merged.Name = strings.TrimSpace(*req.Name)
	}
	if req.DirectivesMD != nil {
		merged.DirectivesMD = *req.DirectivesMD
	}
	if req.Skills != nil {
		merged.Skills = req.Skills
	}
	if req.MCPServers != nil {
		merged.MCPServers = req.MCPServers
	}
	if req.Plugins != nil {
		merged.Plugins = req.Plugins
	}

	// Merge any new MCP secrets with existing sealed secrets. Secrets that do not open
	// (sealed for another profile, or under another key) stop the update rather than
	// being silently dropped.
	existingSecrets, err := s.hub.openMCPSecrets(existing.ID, existing.MCPSecretsEncrypted)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
	sealedSecrets, err := s.hub.sealMCPSecrets(existing.ID, existingSecrets)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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

	if err := s.store.UpdateAgentProfile(r.Context(), existing); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
	writeJSON(w, http.StatusOK, recordToAgentProfile(existing))
}

func (s *Server) handleDeleteAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAgentSetupBindings(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListAgentSetupBindings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bindings": list})
}

type upsertAgentSetupRequest struct {
	ScopeType store.SetupScope        `json:"scope_type"`
	ScopeID   string                  `json:"scope_id"`
	SetupMode protocol.AgentSetupMode `json:"setup_mode,omitempty"`
	ProfileID string                  `json:"profile_id,omitempty"`
}

func (s *Server) handleUpsertAgentSetupBinding(w http.ResponseWriter, r *http.Request) {
	var req upsertAgentSetupRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.ScopeType = store.SetupScope(strings.ToLower(strings.TrimSpace(string(req.ScopeType))))
	req.ScopeID = strings.TrimSpace(req.ScopeID)
	if !isValidSetupScope(req.ScopeType) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid scope_type: " + string(req.ScopeType)})
		return
	}
	if req.ScopeType == store.SetupScopeGlobal && req.ScopeID == "" {
		req.ScopeID = "default"
	}
	if req.ScopeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scope_id is required"})
		return
	}
	if req.SetupMode != "" && !protocol.IsValidAgentSetupMode(string(req.SetupMode)) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid setup_mode: " + string(req.SetupMode)})
		return
	}
	b := store.AgentSetupBinding{
		ScopeType: req.ScopeType,
		ScopeID:   req.ScopeID,
		SetupMode: req.SetupMode,
		ProfileID: strings.TrimSpace(req.ProfileID),
		UpdatedAt: time.Now().UTC(),
	}
	if err := s.store.UpsertAgentSetupBinding(r.Context(), b); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) handleDeleteAgentSetupBinding(w http.ResponseWriter, r *http.Request) {
	scope := store.SetupScope(strings.ToLower(strings.TrimSpace(r.PathValue("scope"))))
	id := strings.TrimSpace(r.PathValue("id"))
	if !isValidSetupScope(scope) || id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid scope and id required"})
		return
	}
	if err := s.store.DeleteAgentSetupBinding(r.Context(), scope, id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// ResolveAgentSetup resolves the effective AgentSetupMode and canonical AgentProfile
// using strict Issue > Project > Machine > Global precedence (SYR-8WRQY).
// Returns (nil, nil) when no binding applies.
func (h *Hub) ResolveAgentSetup(ctx context.Context, issueID, projectID, workerID string, issueTags []string) (*protocol.AgentSetupSpec, error) {
	if h == nil || h.store == nil {
		return nil, nil
	}
	scopes := []struct {
		typ store.SetupScope
		id  string
	}{
		{store.SetupScopeIssue, strings.TrimSpace(issueID)},
		{store.SetupScopeProject, strings.TrimSpace(projectID)},
		{store.SetupScopeMachine, strings.TrimSpace(workerID)},
		{store.SetupScopeGlobal, "default"},
	}

	var (
		mode      protocol.AgentSetupMode
		profileID string
		anyBound  bool
	)
	for _, sc := range scopes {
		if sc.id == "" {
			continue
		}
		b, err := h.store.GetAgentSetupBinding(ctx, sc.typ, sc.id)
		if err != nil {
			continue
		}
		anyBound = true
		if mode == "" && b.SetupMode != "" {
			mode = b.SetupMode
		}
		if profileID == "" && strings.TrimSpace(b.ProfileID) != "" {
			profileID = strings.TrimSpace(b.ProfileID)
		}
		if mode != "" && profileID != "" {
			break
		}
	}

	// The fleet-wide default profile is the global binding; there is no implicit one.
	var (
		profPtr    *protocol.AgentProfile
		mcpSecrets map[string]string
		hash       string
	)
	if profileID != "" {
		if rec, err := h.store.GetAgentProfile(ctx, profileID); err == nil {
			profileID = rec.ID
			p := recordToAgentProfile(rec)
			profPtr = &p
			hash = rec.ContentHash
			var err error
			if mcpSecrets, err = h.openMCPSecrets(rec.ID, rec.MCPSecretsEncrypted); err != nil {
				h.logger.Warn("agent profile's MCP secrets do not open; the profile applies without them", "profile", rec.Name, "err", err)
			}
		}
	}

	if !anyBound && profPtr == nil {
		return nil, nil
	}
	if mode == "" {
		mode = protocol.SetupManaged
	}
	return &protocol.AgentSetupSpec{
		Mode:        mode,
		ProfileID:   profileID,
		ContentHash: hash,
		Profile:     profPtr,
		IssueTags:   issueTags,
		MCPSecrets:  mcpSecrets,
	}, nil
}

// setPolicyAgentSetup implements set_policy(target, directive="agent.setup", constraints={agent_setup, agent_profile}).
func (h *Hub) setPolicyAgentSetup(ctx context.Context, in SetPolicyInput) (SetPolicyResult, error) {
	if in.Constraints == nil {
		return SetPolicyResult{}, errors.New("constraints.agent_setup or constraints.agent_profile is required")
	}
	mode := protocol.AgentSetupMode(strings.ToLower(strings.TrimSpace(in.Constraints.AgentSetup)))
	if mode != "" && !protocol.IsValidAgentSetupMode(string(mode)) {
		return SetPolicyResult{}, fmt.Errorf("invalid agent_setup mode %q (want managed, layered, or host_specific)", mode)
	}
	profileRef := strings.TrimSpace(in.Constraints.AgentProfile)
	if mode == "" && profileRef == "" {
		return SetPolicyResult{}, errors.New("constraints.agent_setup or constraints.agent_profile is required")
	}
	if profileRef != "" {
		if rec, err := h.store.GetAgentProfile(ctx, profileRef); err == nil {
			profileRef = rec.ID
		} else {
			return SetPolicyResult{}, fmt.Errorf("agent profile %q not found", profileRef)
		}
	}

	target := strings.TrimSpace(in.Target)
	scopeType := store.SetupScopeGlobal
	scopeID := "default"
	if target != "" && !strings.EqualFold(target, "global") && !strings.EqualFold(target, "default") {
		if w, err := h.store.GetWorker(ctx, resolveRef(ctx, h.store, ids.Machine, target)); err == nil {
			scopeType, scopeID = store.SetupScopeMachine, w.ID
		} else if p, err := h.store.GetProject(ctx, resolveRef(ctx, h.store, ids.Project, target)); err == nil {
			scopeType, scopeID = store.SetupScopeProject, p.ID
		} else if tk, err := h.store.GetIssue(ctx, target); err == nil {
			scopeType, scopeID = store.SetupScopeIssue, tk.ID
		} else {
			// Allow explicit prefix syntax: "machine:<id>", "project:<id>", "issue:<id>".
			if pref, rest, ok := strings.Cut(target, ":"); ok && isValidSetupScope(store.SetupScope(strings.ToLower(pref))) && strings.TrimSpace(rest) != "" {
				scopeType, scopeID = store.SetupScope(strings.ToLower(pref)), strings.TrimSpace(rest)
			} else {
				scopeType, scopeID = store.SetupScopeMachine, target
			}
		}
	}

	if err := h.store.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		SetupMode: mode,
		ProfileID: profileRef,
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		return SetPolicyResult{}, err
	}
	return SetPolicyResult{
		Message: fmt.Sprintf("Set agent.setup (%s/%s) mode=%s profile=%s", scopeType, scopeID, mode, profileRef),
	}, nil
}
