package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

func TestAgentProfilesAPIAndSecretSealing(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	secretVal := "ghp_super_secret_mcp_token_999"
	body, _ := json.Marshal(map[string]any{
		"name":          "Default Fleet Setup",
		"directives_md": "# Always run unit tests before committing",
		"skills": []map[string]any{
			{"name": "go-testing", "tags": []string{"golang"}, "skill_md": "Run go test ./..."},
		},
		"mcp_servers": map[string]any{
			"github": map[string]any{"transport": "stdio", "command": "gh-mcp"},
		},
		"mcp_secrets": map[string]string{
			"github:GITHUB_TOKEN": secretVal,
		},
		"plugins": map[string]any{
			"claude": []map[string]any{{"id": "superpowers"}},
		},
	})

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/agent-profiles", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/agent-profiles = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretVal) {
		t.Fatalf("POST response leaked MCP secret value")
	}

	var prof protocol.AgentProfile
	if err := json.Unmarshal(rec.Body.Bytes(), &prof); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if prof.ContentHash == "" || prof.Name != "Default Fleet Setup" {
		t.Fatalf("unexpected profile: %+v", prof)
	}
	if len(prof.MCPServers["github"].SecretEnvKeys) != 1 || prof.MCPServers["github"].SecretEnvKeys[0] != "GITHUB_TOKEN" {
		t.Fatalf("expected SecretEnvKeys=[GITHUB_TOKEN], got %+v", prof.MCPServers["github"])
	}

	// Verify stored secrets are sealed with secrets.Box and decrypt cleanly.
	stored, err := srv.store.GetAgentProfile(ctx, prof.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !secrets.IsSealed(stored.MCPSecretsEncrypted) || strings.Contains(stored.MCPSecretsEncrypted, secretVal) {
		t.Fatalf("MCP secrets were not properly sealed")
	}
	opened, err := srv.hub.subscriptions.OpenMCPSecrets(stored.ID, stored.MCPSecretsEncrypted)
	if err != nil || opened["github:GITHUB_TOKEN"] != secretVal {
		t.Fatalf("openMCPSecrets = (%v, %v)", opened, err)
	}

	// Setup binding PUT & GET.
	bindBody := `{"scope_type":"machine","scope_id":"w-mac","setup_mode":"layered","profile_id":"` + prof.ID + `"}`
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/agent-setup", strings.NewReader(bindBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/agent-setup = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent-setup", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "layered") {
		t.Fatalf("GET /api/agent-setup = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAgentSetupPrecedenceAndSetPolicy(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()

	pGlobal, _ := srv.store.CreateAgentProfile(ctx, store.AgentProfileRecord{Name: "global-prof", ContentHash: "h1", DirectivesMD: "global"})
	pProj, _ := srv.store.CreateAgentProfile(ctx, store.AgentProfileRecord{Name: "proj-prof", ContentHash: "h2", DirectivesMD: "proj"})

	// Global = managed + global-prof
	_ = srv.store.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{ScopeType: store.SetupScopeGlobal, ScopeID: "default", SetupMode: protocol.SetupManaged, ProfileID: pGlobal.ID})
	// Machine = layered (inherits global profile)
	_ = srv.store.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{ScopeType: store.SetupScopeMachine, ScopeID: "w-mac", SetupMode: protocol.SetupLayered})
	// Project = proj-prof (inherits machine mode)
	_ = srv.store.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{ScopeType: store.SetupScopeProject, ScopeID: "proj-1", ProfileID: pProj.ID})
	// Issue = host_specific
	_ = srv.store.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{ScopeType: store.SetupScopeIssue, ScopeID: "issue-1", SetupMode: protocol.SetupHostSpecific})

	// Issue wins mode (host_specific), Project wins profile (proj-prof).
	res, err := srv.hub.subscriptions.ResolveAgentSetup(ctx, "issue-1", "proj-1", "w-mac", []string{"golang"})
	if err != nil || res == nil {
		t.Fatalf("ResolveAgentSetup = (%v, %v)", res, err)
	}
	if res.Mode != protocol.SetupHostSpecific || res.ProfileID != pProj.ID {
		t.Fatalf("got mode=%q profile=%q, want host_specific + %s", res.Mode, res.ProfileID, pProj.ID)
	}

	// Without issue override, Machine wins mode (layered), Project wins profile (proj-prof).
	res2, err := srv.hub.subscriptions.ResolveAgentSetup(ctx, "", "proj-1", "w-mac", nil)
	if err != nil || res2 == nil || res2.Mode != protocol.SetupLayered || res2.ProfileID != pProj.ID {
		t.Fatalf("ResolveAgentSetup(no issue) = (%+v, %v)", res2, err)
	}

	// set_policy agent.setup updates machine binding.
	if err := srv.store.UpsertWorker(ctx, store.Worker{ID: "w-linux", Name: "linux-box"}); err != nil {
		t.Fatal(err)
	}
	polRes, err := srv.hub.directives.SetPolicy(ctx, fleetapi.SetPolicyInput{
		Target:    "machine:w-linux",
		Directive: "agent.setup",
		Constraints: &fleetapi.PolicyConstraints{
			AgentSetup:   "layered",
			AgentProfile: "global-prof",
		},
	})
	if err != nil || !strings.Contains(polRes.Message, "layered") {
		t.Fatalf("SetPolicy(agent.setup) = (%+v, %v)", polRes, err)
	}
	res3, _ := srv.hub.subscriptions.ResolveAgentSetup(ctx, "", "", "w-linux", nil)
	if res3 == nil || res3.Mode != protocol.SetupLayered || res3.ProfileID != pGlobal.ID {
		t.Fatalf("ResolveAgentSetup(w-linux) = %+v", res3)
	}
}

// agent.setup is audited when applied, refused under confirm, and never binds a
// target that names nothing.
func TestSetPolicyAgentSetupHonoursPolicyWrites(t *testing.T) {
	t.Parallel()
	srv, _ := newSecurityTestServer(t, func(c *config.ControllerConfig) {
		c.NoAuth = true
	})
	ctx := context.Background()
	if err := srv.store.UpsertWorker(ctx, store.Worker{ID: "w-linux", Name: "linux-box"}); err != nil {
		t.Fatal(err)
	}
	in := fleetapi.SetPolicyInput{Target: "linux-box", Directive: "agent.setup", Constraints: &fleetapi.PolicyConstraints{AgentSetup: "layered"}}

	// A typo is an error, not a machine binding that never applies.
	typo := in
	typo.Target = "linux-bx"
	if _, err := srv.hub.directives.SetPolicy(ctx, typo); err == nil {
		t.Fatal("SetPolicy(agent.setup, unknown target) succeeded")
	}
	typo.Target = "machine:nope"
	if _, err := srv.hub.directives.SetPolicy(ctx, typo); err == nil {
		t.Fatal("SetPolicy(agent.setup, machine:nope) succeeded")
	}
	if list, _ := srv.store.ListAgentSetupBindings(ctx); len(list) != 0 {
		t.Fatalf("bindings after failed set_policy = %+v", list)
	}

	// Under confirm, the Orchestrator cannot rewrite bindings.
	if err := srv.store.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesConfirm)}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.hub.directives.SetPolicy(ctx, in); err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("SetPolicy(agent.setup) under confirm = %v, want refusal", err)
	}
	if _, err := srv.store.GetAgentSetupBinding(ctx, store.SetupScopeMachine, "w-linux"); err == nil {
		t.Fatal("agent.setup under confirm wrote a binding")
	}

	// Under tighten, it applies by machine name and is audited.
	if err := srv.store.SetSettings(ctx, map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesTighten)}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.hub.directives.SetPolicy(ctx, in); err != nil {
		t.Fatalf("SetPolicy(agent.setup) = %v", err)
	}
	b, err := srv.store.GetAgentSetupBinding(ctx, store.SetupScopeMachine, "w-linux")
	if err != nil || b.SetupMode != protocol.SetupLayered {
		t.Fatalf("binding = (%+v, %v)", b, err)
	}
	evs, _ := srv.store.ListAudit(ctx, store.AuditFilter{Action: subscription.AuditAgentSetupSet})
	if len(evs) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(evs))
	}
}
