package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func TestAgentProfilesAndSetupBindingsCRUD(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	created, err := st.CreateAgentProfile(ctx, store.AgentProfileRecord{
		Name:                "Default Fleet Setup",
		ContentHash:         "abc123",
		DirectivesMD:        "# Always run tests",
		SkillsJSON:          `[{"name":"go-testing","tags":["golang"],"skill_md":"run go test"}]`,
		MCPServersJSON:      `{"github":{"transport":"stdio","command":"gh-mcp"}}`,
		MCPSecretsEncrypted: "enc:v1:sealed",
		PluginsJSON:         `{"claude":[{"id":"superpowers"}]}`,
	})
	if err != nil {
		t.Fatalf("CreateAgentProfile: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("expected generated ID")
	}

	// Duplicate name rejected.
	_, err = st.CreateAgentProfile(ctx, store.AgentProfileRecord{
		Name:        "Default Fleet Setup",
		ContentHash: "xyz",
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate err = %v, want ErrConflict", err)
	}

	got, err := st.GetAgentProfile(ctx, "Default Fleet Setup")
	if err != nil || got.ID != created.ID || got.MCPSecretsEncrypted != "enc:v1:sealed" {
		t.Fatalf("GetAgentProfile = (%+v, %v)", got, err)
	}

	got.DirectivesMD = "# Updated directives"
	got.ContentHash = "def456"
	if err := st.UpdateAgentProfile(ctx, got); err != nil {
		t.Fatalf("UpdateAgentProfile: %v", err)
	}

	list, err := st.ListAgentProfiles(ctx)
	if err != nil || len(list) != 1 || list[0].ContentHash != "def456" {
		t.Fatalf("ListAgentProfiles = (%+v, %v)", list, err)
	}

	// Setup bindings CRUD.
	if err := st.UpsertAgentSetupBinding(ctx, store.AgentSetupBinding{
		ScopeType: store.SetupScopeMachine,
		ScopeID:   "w-mac",
		SetupMode: protocol.SetupLayered,
		ProfileID: created.ID,
	}); err != nil {
		t.Fatalf("UpsertAgentSetupBinding: %v", err)
	}
	b, err := st.GetAgentSetupBinding(ctx, store.SetupScopeMachine, "w-mac")
	if err != nil || b.SetupMode != protocol.SetupLayered || b.ProfileID != created.ID {
		t.Fatalf("GetAgentSetupBinding = (%+v, %v)", b, err)
	}
	if err := st.DeleteAgentSetupBinding(ctx, store.SetupScopeMachine, "w-mac"); err != nil {
		t.Fatalf("DeleteAgentSetupBinding: %v", err)
	}
	if _, err := st.GetAgentSetupBinding(ctx, store.SetupScopeMachine, "w-mac"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}

	if err := st.DeleteAgentProfile(ctx, created.ID); err != nil {
		t.Fatalf("DeleteAgentProfile: %v", err)
	}
	if _, err := st.GetAgentProfile(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProfile after delete = %v, want ErrNotFound", err)
	}
}
