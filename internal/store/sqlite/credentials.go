package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store"
)

func (s *SQLiteStore) CreateCredentialProfile(ctx context.Context, p store.CredentialProfile) (store.CredentialProfile, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(p.ID) == "" {
		p.ID = "cred_" + ids.UUID()
	}
	if strings.TrimSpace(p.Status) == "" {
		p.Status = store.CredStatusActive
	}
	if p.MaxConcurrentSlots <= 0 {
		p.MaxConcurrentSlots = 2
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	var expAt, coolAt any
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		expAt = formatTime(*p.ExpiresAt)
	}
	if p.CooldownUntil != nil && !p.CooldownUntil.IsZero() {
		coolAt = formatTime(*p.CooldownUntil)
	}
	refreshInt := 0
	if p.RefreshSupported {
		refreshInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO credential_profiles (
			id, name, provider, auth_type, encrypted_payload,
			expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
			max_concurrent_slots, active_slots, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.Provider, p.AuthType, p.EncryptedPayload,
		expAt, refreshInt, p.Status, coolAt, p.CooldownReason,
		p.MaxConcurrentSlots, p.ActiveSlots, formatTime(p.CreatedAt), formatTime(p.UpdatedAt),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return store.CredentialProfile{}, fmt.Errorf("credential profile %q already exists: %w", p.Name, store.ErrConflict)
		}
		return store.CredentialProfile{}, fmt.Errorf("insert credential profile: %w", err)
	}
	return p, nil
}

func scanCredentialProfile(row interface{ Scan(...any) error }) (store.CredentialProfile, error) {
	var (
		p                 store.CredentialProfile
		expAt, coolAt     sql.NullString
		refreshInt        int
		createdAt, updAt  string
	)
	err := row.Scan(
		&p.ID, &p.Name, &p.Provider, &p.AuthType, &p.EncryptedPayload,
		&expAt, &refreshInt, &p.Status, &coolAt, &p.CooldownReason,
		&p.MaxConcurrentSlots, &p.ActiveSlots, &createdAt, &updAt,
	)
	if err != nil {
		return store.CredentialProfile{}, err
	}
	p.ExpiresAt = parseTimePtr(expAt)
	p.CooldownUntil = parseTimePtr(coolAt)
	p.RefreshSupported = refreshInt != 0
	p.CreatedAt = parseTime(createdAt)
	p.UpdatedAt = parseTime(updAt)
	return p, nil
}

func (s *SQLiteStore) GetCredentialProfile(ctx context.Context, idOrName string) (store.CredentialProfile, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, provider, auth_type, encrypted_payload,
		       expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
		       max_concurrent_slots, active_slots, created_at, updated_at
		FROM credential_profiles
		WHERE id = ? OR name = ?
		LIMIT 1`, idOrName, idOrName)
	p, err := scanCredentialProfile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CredentialProfile{}, store.ErrNotFound
	}
	if err != nil {
		return store.CredentialProfile{}, fmt.Errorf("get credential profile %q: %w", idOrName, err)
	}
	return p, nil
}

func (s *SQLiteStore) ListCredentialProfiles(ctx context.Context, f store.CredentialProfileFilter) ([]store.CredentialProfile, error) {
	var (
		where []string
		args  []any
	)
	if p := strings.TrimSpace(f.Provider); p != "" {
		where = append(where, "provider = ?")
		args = append(args, p)
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		where = append(where, "status = ?")
		args = append(args, st)
	}
	q := `
		SELECT id, name, provider, auth_type, encrypted_payload,
		       expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
		       max_concurrent_slots, active_slots, created_at, updated_at
		FROM credential_profiles`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY provider ASC, name ASC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list credential profiles: %w", err)
	}
	defer rows.Close()

	out := []store.CredentialProfile{}
	for rows.Next() {
		p, err := scanCredentialProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("scan credential profile: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) UpdateCredentialProfile(ctx context.Context, p store.CredentialProfile) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	var expAt, coolAt any
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		expAt = formatTime(*p.ExpiresAt)
	}
	if p.CooldownUntil != nil && !p.CooldownUntil.IsZero() {
		coolAt = formatTime(*p.CooldownUntil)
	}
	refreshInt := 0
	if p.RefreshSupported {
		refreshInt = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE credential_profiles SET
			name = ?, provider = ?, auth_type = ?, encrypted_payload = ?,
			expires_at = ?, refresh_supported = ?, status = ?,
			cooldown_until = ?, cooldown_reason = ?,
			max_concurrent_slots = ?, updated_at = ?
		WHERE id = ?`,
		p.Name, p.Provider, p.AuthType, p.EncryptedPayload,
		expAt, refreshInt, p.Status,
		coolAt, p.CooldownReason,
		p.MaxConcurrentSlots, formatTime(p.UpdatedAt),
		p.ID,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("credential profile %q already exists: %w", p.Name, store.ErrConflict)
		}
		return fmt.Errorf("update credential profile %q: %w", p.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *SQLiteStore) DeleteCredentialProfile(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM credential_profiles WHERE id = ? OR name = ?`, id, id)
	if err != nil {
		return fmt.Errorf("delete credential profile %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// AcquireCredentialSlot takes one run slot of a subscription that can run (active, or
// cooling down: the hub decides when a cooling-down one is used) and has a slot free.
func (s *SQLiteStore) AcquireCredentialSlot(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE credential_profiles
		SET active_slots = active_slots + 1, updated_at = ?
		WHERE id = ? AND status IN (?, ?) AND active_slots < max_concurrent_slots`,
		formatTime(time.Now().UTC()), id, store.CredStatusActive, store.CredStatusCoolingDown,
	)
	if err != nil {
		return false, fmt.Errorf("acquire credential slot %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *SQLiteStore) ReleaseCredentialSlot(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE credential_profiles
		SET active_slots = CASE WHEN active_slots > 0 THEN active_slots - 1 ELSE 0 END,
		    updated_at = ?
		WHERE id = ?`,
		formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("release credential slot %q: %w", id, err)
	}
	return nil
}

func (s *SQLiteStore) ResetAllCredentialActiveSlots(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE credential_profiles SET active_slots = 0 WHERE active_slots != 0`)
	if err != nil {
		return fmt.Errorf("reset credential active slots: %w", err)
	}
	return nil
}

func (s *SQLiteStore) RecoverExpiredCredentialCooldowns(ctx context.Context, now time.Time) (int64, error) {
	ts := formatTime(now)
	res, err := s.db.ExecContext(ctx, `
		UPDATE credential_profiles
		SET status = ?, cooldown_until = NULL, cooldown_reason = '', updated_at = ?
		WHERE status = ? AND cooldown_until IS NOT NULL AND cooldown_until <= ?`,
		store.CredStatusActive, ts, store.CredStatusCoolingDown, ts,
	)
	if err != nil {
		return 0, fmt.Errorf("recover credential cooldowns: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
