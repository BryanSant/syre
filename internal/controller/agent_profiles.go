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

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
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
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, rec := range recs {
		out = append(out, recordToAgentProfile(rec))
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

func (s *Server) handleGetAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rec, err := s.store.GetAgentProfile(r.Context(), id)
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
	sealedSecrets, err := s.hub.sealMCPSecrets(id, req.MCPSecrets)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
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
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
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

func (s *Server) handleUpdateAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.store.GetAgentProfile(r.Context(), id)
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
	sealedSecrets, err := s.hub.sealMCPSecrets(existing.ID, existingSecrets)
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

	if err := s.store.UpdateAgentProfile(r.Context(), existing); err != nil {
		if errors.Is(err, store.ErrConflict) {
			hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, recordToAgentProfile(existing))
}

func (s *Server) handleDeleteAgentProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteAgentProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "agent profile not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastAgentProfilesChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAgentSetupBindings(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListAgentSetupBindings(r.Context())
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

func (s *Server) handleUpsertAgentSetupBinding(w http.ResponseWriter, r *http.Request) {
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
	if err := s.store.UpsertAgentSetupBinding(r.Context(), b); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, b)
}

func (s *Server) handleDeleteAgentSetupBinding(w http.ResponseWriter, r *http.Request) {
	scope := store.SetupScope(strings.ToLower(strings.TrimSpace(r.PathValue("scope"))))
	id := strings.TrimSpace(r.PathValue("id"))
	if !isValidSetupScope(scope) || id == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "valid scope and id required"})
		return
	}
	if err := s.store.DeleteAgentSetupBinding(r.Context(), scope, id); err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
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

// AuditAgentSetupSet is the audit action for an agent.setup binding set by set_policy.
const AuditAgentSetupSet = "agent_setup.set"

// setPolicyAgentSetup implements set_policy(target, directive="agent.setup", constraints={agent_setup, agent_profile}).
// A binding changes what runs (mode, profile, MCP servers and secrets), so under
// orchestrator_policy_writes=confirm it is the user's to make; otherwise it is
// applied, audited and recorded in the fleet timeline.
func (h *Hub) setPolicyAgentSetup(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
	if in.Constraints == nil {
		return fleetapi.SetPolicyResult{}, errors.New("constraints.agent_setup or constraints.agent_profile is required")
	}
	mode := protocol.AgentSetupMode(strings.ToLower(strings.TrimSpace(in.Constraints.AgentSetup)))
	if mode != "" && !protocol.IsValidAgentSetupMode(string(mode)) {
		return fleetapi.SetPolicyResult{}, fmt.Errorf("invalid agent_setup mode %q (want managed, layered, or host_specific)", mode)
	}
	profileRef := strings.TrimSpace(in.Constraints.AgentProfile)
	if mode == "" && profileRef == "" {
		return fleetapi.SetPolicyResult{}, errors.New("constraints.agent_setup or constraints.agent_profile is required")
	}
	if profileRef != "" {
		rec, err := h.store.GetAgentProfile(ctx, profileRef)
		if err != nil {
			return fleetapi.SetPolicyResult{}, fmt.Errorf("agent profile %q not found", profileRef)
		}
		profileRef = rec.ID
	}
	scopeType, scopeID, err := h.agentSetupScope(ctx, in.Target)
	if err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	if h.directives.PolicyWrites(ctx) == directive.PolicyWritesConfirm {
		return fleetapi.SetPolicyResult{}, errors.New("orchestrator_policy_writes is confirm: agent.setup is the user's to change; ask the user to set it in Settings")
	}
	b := store.AgentSetupBinding{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		SetupMode: mode,
		ProfileID: profileRef,
		UpdatedAt: time.Now().UTC(),
	}
	causedBy := h.directives.OrchestratorCause(ctx)
	ctx = cause.With(context.WithoutCancel(ctx), causedBy)
	if err := h.store.UpsertAgentSetupBinding(ctx, b); err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	msg := fmt.Sprintf("%s set agent.setup on %s/%s: mode=%s profile=%s", textutil.Capitalize(cause.DescribeActor(causedBy)), scopeType, scopeID, mode, profileRef)
	if r := strings.TrimSpace(in.Reason); r != "" {
		msg += ": " + r
	}
	meta := audit.Meta(map[string]any{"scope_type": scopeType, "scope_id": scopeID, "setup_mode": mode, "profile_id": profileRef, "reason": strings.TrimSpace(in.Reason)})
	workerID := ""
	if scopeType == store.SetupScopeMachine {
		workerID = scopeID
	}
	h.recordFleetEvent(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: AuditAgentSetupSet, WorkerID: workerID, Summary: msg, MetaJSON: meta})
	h.recordAudit(ctx, store.AuditEvent{Action: AuditAgentSetupSet, WorkerID: workerID, Message: msg, MetaJSON: meta})
	return fleetapi.SetPolicyResult{Message: msg}, nil
}

// agentSetupScope resolves a set_policy agent.setup target to an existing scope:
// "global"/"default"/"" is the fleet default; "machine:", "project:" or "issue:"
// names the scope explicitly; otherwise a machine (id, sid or name), then a
// project, then an issue. A target that names nothing is an error, never a
// binding that would silently never apply.
func (h *Hub) agentSetupScope(ctx context.Context, target string) (store.SetupScope, string, error) {
	target = strings.TrimSpace(target)
	if target == "" || strings.EqualFold(target, "global") || strings.EqualFold(target, "default") {
		return store.SetupScopeGlobal, "default", nil
	}
	machine := func(ref string) (string, bool) {
		w, err := h.store.GetWorker(ctx, h.resolveMachine(ctx, ref))
		return w.ID, err == nil
	}
	project := func(ref string) (string, bool) {
		p, err := h.store.GetProject(ctx, ids.Resolve(ctx, h.store, ids.Project, ref))
		return p.ID, err == nil
	}
	issue := func(ref string) (string, bool) {
		tk, err := h.store.GetIssue(ctx, ids.Resolve(ctx, h.store, ids.Issue, ref))
		return tk.ID, err == nil
	}
	if pref, rest, ok := strings.Cut(target, ":"); ok {
		rest = strings.TrimSpace(rest)
		var (
			id    string
			found bool
		)
		scope := store.SetupScope(strings.ToLower(strings.TrimSpace(pref)))
		switch scope {
		case store.SetupScopeMachine:
			id, found = machine(rest)
		case store.SetupScopeProject:
			id, found = project(rest)
		case store.SetupScopeIssue:
			id, found = issue(rest)
		case store.SetupScopeGlobal:
			return store.SetupScopeGlobal, "default", nil
		}
		if isValidSetupScope(scope) {
			if !found {
				return "", "", fmt.Errorf("no %s %q", scope, rest)
			}
			return scope, id, nil
		}
	}
	if id, ok := machine(target); ok {
		return store.SetupScopeMachine, id, nil
	}
	if id, ok := project(target); ok {
		return store.SetupScopeProject, id, nil
	}
	if id, ok := issue(target); ok {
		return store.SetupScopeIssue, id, nil
	}
	return "", "", fmt.Errorf("target %q is not a machine, project or issue (use global for the fleet default)", target)
}
