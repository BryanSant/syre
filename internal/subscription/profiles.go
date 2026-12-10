package subscription

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
)

// Agent profiles (directives, skills, MCP servers and their sealed secrets, plugins) and
// the setup bindings that say which profile and setup mode a session runs with, by
// issue, project, machine or the fleet default (SYR-8WRQY).

// isValidSetupScope reports whether scope is a setup binding scope.
func isValidSetupScope(scope store.SetupScope) bool {
	switch scope {
	case store.SetupScopeGlobal, store.SetupScopeMachine, store.SetupScopeProject, store.SetupScopeIssue:
		return true
	default:
		return false
	}
}

// recordToAgentProfile is a stored profile as the wire carries it (its secrets stay sealed).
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
func (s *Service) sealMCPSecrets(id string, secretsMap map[string]string) (string, error) {
	if len(secretsMap) == 0 {
		return "", nil
	}
	box := s.secretBox()
	if box == nil {
		return "", errors.New("secret box not initialized")
	}
	raw, err := json.Marshal(secretsMap)
	if err != nil {
		return "", fmt.Errorf("marshal mcp secrets: %w", err)
	}
	return box.Seal(secrets.AgentProfileMCPSecrets(id), string(raw))
}

// OpenMCPSecrets opens agent profile id's sealed MCP secrets.
func (s *Service) OpenMCPSecrets(id, enc string) (map[string]string, error) {
	if strings.TrimSpace(enc) == "" {
		return nil, nil
	}
	box := s.secretBox()
	if box == nil {
		return nil, errors.New("secret box not initialized")
	}
	pt, err := box.Open(secrets.AgentProfileMCPSecrets(id), enc)
	if err != nil {
		return nil, fmt.Errorf("open the MCP secrets of agent profile %s: %w", id, err)
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(pt), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// broadcastProfilesChanged sends browsers the agent profiles.
func (s *Service) broadcastProfilesChanged(ctx context.Context) {
	if s == nil || s.st == nil {
		return
	}
	recs, err := s.st.ListAgentProfiles(ctx)
	if err != nil {
		return
	}
	out := make([]protocol.AgentProfile, 0, len(recs))
	for _, r := range recs {
		out = append(out, recordToAgentProfile(r))
	}
	s.updates.Broadcast(protocol.FleetKindAgentProfiles, out)
}

// ResolveAgentSetup resolves the effective AgentSetupMode and canonical AgentProfile
// using strict Issue > Project > Machine > Global precedence (SYR-8WRQY).
// Returns (nil, nil) when no binding applies.
func (s *Service) ResolveAgentSetup(ctx context.Context, issueID, projectID, workerID string, issueTags []string) (*protocol.AgentSetupSpec, error) {
	if s == nil || s.st == nil {
		return nil, nil
	}
	mode, profileID, anyBound := s.boundSetup(ctx, issueID, projectID, workerID)

	// The fleet-wide default profile is the global binding; there is no implicit one.
	var (
		profPtr    *protocol.AgentProfile
		mcpSecrets map[string]string
		hash       string
	)
	if profileID != "" {
		if rec, err := s.st.GetAgentProfile(ctx, profileID); err == nil {
			profileID = rec.ID
			p := recordToAgentProfile(rec)
			profPtr = &p
			hash = rec.ContentHash
			var err error
			if mcpSecrets, err = s.OpenMCPSecrets(rec.ID, rec.MCPSecretsEncrypted); err != nil {
				s.logger.Warn("agent profile's MCP secrets do not open; the profile applies without them", "profile", rec.Name, "err", err)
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

// boundSetup walks the bindings from the issue's to the fleet default and returns the
// first setup mode and the first profile any of them sets, and whether any binding
// applies at all.
func (s *Service) boundSetup(ctx context.Context, issueID, projectID, workerID string) (mode protocol.AgentSetupMode, profileID string, anyBound bool) {
	scopes := []struct {
		typ store.SetupScope
		id  string
	}{
		{store.SetupScopeIssue, strings.TrimSpace(issueID)},
		{store.SetupScopeProject, strings.TrimSpace(projectID)},
		{store.SetupScopeMachine, strings.TrimSpace(workerID)},
		{store.SetupScopeGlobal, "default"},
	}
	for _, sc := range scopes {
		if sc.id == "" {
			continue
		}
		b, err := s.st.GetAgentSetupBinding(ctx, sc.typ, sc.id)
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
	return mode, profileID, anyBound
}

// AuditAgentSetupSet is the audit action for an agent.setup binding set by set_policy.
const AuditAgentSetupSet = "agent_setup.set"

// SetPolicyAgentSetup implements set_policy(target, directive="agent.setup",
// constraints={agent_setup, agent_profile}). A binding changes what runs (mode, profile,
// MCP servers and secrets), so under orchestrator_policy_writes=confirm it is the
// user's to make; otherwise it is applied, audited and recorded in the fleet timeline.
func (s *Service) SetPolicyAgentSetup(ctx context.Context, in fleetapi.SetPolicyInput) (fleetapi.SetPolicyResult, error) {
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
		rec, err := s.st.GetAgentProfile(ctx, profileRef)
		if err != nil {
			return fleetapi.SetPolicyResult{}, fmt.Errorf("agent profile %q not found", profileRef)
		}
		profileRef = rec.ID
	}
	scopeType, scopeID, err := s.agentSetupScope(ctx, in.Target)
	if err != nil {
		return fleetapi.SetPolicyResult{}, err
	}
	if s.policy.WritesConfirm(ctx) {
		return fleetapi.SetPolicyResult{}, errors.New("orchestrator_policy_writes is confirm: agent.setup is the user's to change; ask the user to set it in Settings")
	}
	b := store.AgentSetupBinding{
		ScopeType: scopeType,
		ScopeID:   scopeID,
		SetupMode: mode,
		ProfileID: profileRef,
		UpdatedAt: time.Now().UTC(),
	}
	causedBy := s.policy.OrchestratorCause(ctx)
	ctx = cause.With(context.WithoutCancel(ctx), causedBy)
	if err := s.st.UpsertAgentSetupBinding(ctx, b); err != nil {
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
	s.timeline.Record(ctx, store.FleetEvent{Kind: store.EventKindAction, Action: AuditAgentSetupSet, WorkerID: workerID, Summary: msg, MetaJSON: meta})
	s.audit.Record(ctx, store.AuditEvent{Action: AuditAgentSetupSet, WorkerID: workerID, Message: msg, MetaJSON: meta})
	return fleetapi.SetPolicyResult{Message: msg}, nil
}

// agentSetupScope resolves a set_policy agent.setup target to an existing scope:
// "global"/"default"/"" is the fleet default; "machine:", "project:" or "issue:"
// names the scope explicitly; otherwise a machine (id, sid or name), then a
// project, then an issue. A target that names nothing is an error, never a
// binding that would silently never apply.
func (s *Service) agentSetupScope(ctx context.Context, target string) (store.SetupScope, string, error) {
	target = strings.TrimSpace(target)
	if target == "" || strings.EqualFold(target, "global") || strings.EqualFold(target, "default") {
		return store.SetupScopeGlobal, "default", nil
	}
	machine := func(ref string) (string, bool) {
		w, err := s.st.GetWorker(ctx, s.machines.Resolve(ctx, ref))
		return w.ID, err == nil
	}
	project := func(ref string) (string, bool) {
		p, err := s.st.GetProject(ctx, ids.Resolve(ctx, s.st, ids.Project, ref))
		return p.ID, err == nil
	}
	issue := func(ref string) (string, bool) {
		tk, err := s.st.GetIssue(ctx, ids.Resolve(ctx, s.st, ids.Issue, ref))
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

// normalizeAgentProfileInputs fills a profile request's empty collections, lists each
// MCP server's secret env keys from the secrets given ("<server>:<key>"), and returns
// the profile with its content hash and its skills, MCP servers and plugins as JSON.
func normalizeAgentProfileInputs(req UpsertAgentProfileRequest) (protocol.AgentProfile, string, string, string) {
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
