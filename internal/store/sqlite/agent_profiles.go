package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func (s *SQLiteStore) CreateAgentProfile(ctx context.Context, p store.AgentProfileRecord) (store.AgentProfileRecord, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(p.ID) == "" {
		p.ID = "prof_" + ids.UUID()
	}
	if p.SkillsJSON == "" {
		p.SkillsJSON = "[]"
	}
	if p.MCPServersJSON == "" {
		p.MCPServersJSON = "{}"
	}
	if p.PluginsJSON == "" {
		p.PluginsJSON = "{}"
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_profiles (
			id, name, content_hash, directives_md, skills_json,
			mcp_servers_json, mcp_secrets_encrypted, plugins_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.ContentHash, p.DirectivesMD, p.SkillsJSON,
		p.MCPServersJSON, p.MCPSecretsEncrypted, p.PluginsJSON,
		formatTime(p.CreatedAt), formatTime(p.UpdatedAt),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return store.AgentProfileRecord{}, fmt.Errorf("agent profile %q already exists: %w", p.Name, store.ErrConflict)
		}
		return store.AgentProfileRecord{}, fmt.Errorf("insert agent profile: %w", err)
	}
	return p, nil
}

func scanAgentProfile(row interface{ Scan(...any) error }) (store.AgentProfileRecord, error) {
	var (
		p                store.AgentProfileRecord
		createdAt, updAt string
	)
	err := row.Scan(
		&p.ID, &p.Name, &p.ContentHash, &p.DirectivesMD, &p.SkillsJSON,
		&p.MCPServersJSON, &p.MCPSecretsEncrypted, &p.PluginsJSON, &createdAt, &updAt,
	)
	if err != nil {
		return store.AgentProfileRecord{}, err
	}
	p.CreatedAt = parseTime(createdAt)
	p.UpdatedAt = parseTime(updAt)
	return p, nil
}

func (s *SQLiteStore) GetAgentProfile(ctx context.Context, idOrName string) (store.AgentProfileRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, content_hash, directives_md, skills_json,
		       mcp_servers_json, mcp_secrets_encrypted, plugins_json, created_at, updated_at
		FROM agent_profiles
		WHERE id = ? OR name = ?
		LIMIT 1`, idOrName, idOrName)
	p, err := scanAgentProfile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AgentProfileRecord{}, store.ErrNotFound
	}
	if err != nil {
		return store.AgentProfileRecord{}, fmt.Errorf("get agent profile %q: %w", idOrName, err)
	}
	return p, nil
}

func (s *SQLiteStore) ListAgentProfiles(ctx context.Context) ([]store.AgentProfileRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, content_hash, directives_md, skills_json,
		       mcp_servers_json, mcp_secrets_encrypted, plugins_json, created_at, updated_at
		FROM agent_profiles
		ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list agent profiles: %w", err)
	}
	defer rows.Close()

	out := []store.AgentProfileRecord{}
	for rows.Next() {
		p, err := scanAgentProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("scan agent profile: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) UpdateAgentProfile(ctx context.Context, p store.AgentProfileRecord) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE agent_profiles SET
			name = ?, content_hash = ?, directives_md = ?, skills_json = ?,
			mcp_servers_json = ?, mcp_secrets_encrypted = ?, plugins_json = ?, updated_at = ?
		WHERE id = ?`,
		p.Name, p.ContentHash, p.DirectivesMD, p.SkillsJSON,
		p.MCPServersJSON, p.MCPSecretsEncrypted, p.PluginsJSON, formatTime(p.UpdatedAt),
		p.ID,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("agent profile %q already exists: %w", p.Name, store.ErrConflict)
		}
		return fmt.Errorf("update agent profile %q: %w", p.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) DeleteAgentProfile(ctx context.Context, idOrName string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agent_profiles WHERE id = ? OR name = ?`, idOrName, idOrName)
	if err != nil {
		return fmt.Errorf("delete agent profile %q: %w", idOrName, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) UpsertAgentSetupBinding(ctx context.Context, b store.AgentSetupBinding) error {
	if b.UpdatedAt.IsZero() {
		b.UpdatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_setup_bindings (scope_type, scope_id, setup_mode, profile_id, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(scope_type, scope_id) DO UPDATE SET
			setup_mode = excluded.setup_mode,
			profile_id = excluded.profile_id,
			updated_at = excluded.updated_at`,
		b.ScopeType, b.ScopeID, string(b.SetupMode), b.ProfileID, formatTime(b.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert agent setup binding (%s/%s): %w", b.ScopeType, b.ScopeID, err)
	}
	return nil
}

func (s *SQLiteStore) GetAgentSetupBinding(ctx context.Context, scopeType, scopeID string) (store.AgentSetupBinding, error) {
	var (
		b      store.AgentSetupBinding
		mode   string
		updStr string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT scope_type, scope_id, setup_mode, profile_id, updated_at
		FROM agent_setup_bindings
		WHERE scope_type = ? AND scope_id = ?`, scopeType, scopeID).
		Scan(&b.ScopeType, &b.ScopeID, &mode, &b.ProfileID, &updStr)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AgentSetupBinding{}, store.ErrNotFound
	}
	if err != nil {
		return store.AgentSetupBinding{}, fmt.Errorf("get agent setup binding (%s/%s): %w", scopeType, scopeID, err)
	}
	b.SetupMode = protocol.AgentSetupMode(mode)
	b.UpdatedAt = parseTime(updStr)
	return b, nil
}

func (s *SQLiteStore) ListAgentSetupBindings(ctx context.Context) ([]store.AgentSetupBinding, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope_type, scope_id, setup_mode, profile_id, updated_at
		FROM agent_setup_bindings
		ORDER BY scope_type ASC, scope_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list agent setup bindings: %w", err)
	}
	defer rows.Close()

	out := []store.AgentSetupBinding{}
	for rows.Next() {
		var (
			b      store.AgentSetupBinding
			mode   string
			updStr string
		)
		if err := rows.Scan(&b.ScopeType, &b.ScopeID, &mode, &b.ProfileID, &updStr); err != nil {
			return nil, fmt.Errorf("scan agent setup binding: %w", err)
		}
		b.SetupMode = protocol.AgentSetupMode(mode)
		b.UpdatedAt = parseTime(updStr)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteAgentSetupBinding(ctx context.Context, scopeType, scopeID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agent_setup_bindings WHERE scope_type = ? AND scope_id = ?`, scopeType, scopeID)
	if err != nil {
		return fmt.Errorf("delete agent setup binding (%s/%s): %w", scopeType, scopeID, err)
	}
	return nil
}
