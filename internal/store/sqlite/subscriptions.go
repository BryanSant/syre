package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func (s *SQLiteStore) CreateSubscription(ctx context.Context, p store.Subscription) (store.Subscription, error) {
	now := time.Now().UTC()
	// The id is the caller's: the encrypted payload is sealed for it (store.NewSubscriptionID).
	if strings.TrimSpace(p.ID) == "" {
		return store.Subscription{}, errors.New("insert subscription: the id is required")
	}
	p.Version = 0
	if p.Status == "" {
		p.Status = protocol.SubscriptionStatusActive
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
		expAt = FormatTime(*p.ExpiresAt)
	}
	if p.CooldownUntil != nil && !p.CooldownUntil.IsZero() {
		coolAt = FormatTime(*p.CooldownUntil)
	}
	refreshInt := 0
	if p.RefreshSupported {
		refreshInt = 1
	}
	err := s.queryRow(ctx, `
		INSERT INTO subscriptions (
			id, name, provider, auth_type, encrypted_payload,
			expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
			max_concurrent_slots, active_slots, created_at, updated_at, version,
			position, default_model, default_effort
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0,
			(SELECT COALESCE(MAX(position), 0) + 1 FROM subscriptions), ?, ?)
		RETURNING position`,
		p.ID, p.Name, p.Provider, p.AuthType, p.EncryptedPayload,
		expAt, refreshInt, p.Status, coolAt, p.CooldownReason,
		p.MaxConcurrentSlots, p.ActiveSlots, FormatTime(p.CreatedAt), FormatTime(p.UpdatedAt),
		p.DefaultModel, p.DefaultEffort,
	).Scan(&p.Position)
	if err != nil {
		if IsUnique(err) {
			return store.Subscription{}, fmt.Errorf("subscription %q already exists: %w", p.Name, store.ErrConflict)
		}
		return store.Subscription{}, fmt.Errorf("insert subscription: %w", err)
	}
	return p, nil
}

func scanSubscription(row interface{ Scan(...any) error }) (store.Subscription, error) {
	var (
		p                store.Subscription
		expAt, coolAt    sql.NullString
		refreshInt       int
		createdAt, updAt string
	)
	err := row.Scan(
		&p.ID, &p.Name, &p.Provider, &p.AuthType, &p.EncryptedPayload,
		&expAt, &refreshInt, &p.Status, &coolAt, &p.CooldownReason,
		&p.MaxConcurrentSlots, &p.ActiveSlots, &createdAt, &updAt, &p.Version,
		&p.Position, &p.DefaultModel, &p.DefaultEffort,
	)
	if err != nil {
		return store.Subscription{}, err
	}
	p.ExpiresAt = ParseNullTime(expAt)
	p.CooldownUntil = ParseNullTime(coolAt)
	p.RefreshSupported = refreshInt != 0
	p.CreatedAt = ParseTime(createdAt)
	p.UpdatedAt = ParseTime(updAt)
	return p, nil
}

func (s *SQLiteStore) GetSubscription(ctx context.Context, idOrName string) (store.Subscription, error) {
	row := s.queryRow(ctx, `
		SELECT id, name, provider, auth_type, encrypted_payload,
		       expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
		       max_concurrent_slots, active_slots, created_at, updated_at, version,
		       position, default_model, default_effort
		FROM subscriptions
		WHERE id = ? OR name = ?
		LIMIT 1`, idOrName, idOrName)
	p, err := scanSubscription(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Subscription{}, store.ErrNotFound
	}
	if err != nil {
		return store.Subscription{}, fmt.Errorf("get subscription %q: %w", idOrName, err)
	}
	return p, nil
}

func (s *SQLiteStore) ListSubscriptions(ctx context.Context, f store.SubscriptionFilter) ([]store.Subscription, error) {
	var (
		where []string
		args  []any
	)
	if p := strings.TrimSpace(f.Provider); p != "" {
		where = append(where, "provider = ?")
		args = append(args, p)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, string(f.Status))
	}
	q := `
		SELECT id, name, provider, auth_type, encrypted_payload,
		       expires_at, refresh_supported, status, cooldown_until, cooldown_reason,
		       max_concurrent_slots, active_slots, created_at, updated_at, version,
		       position, default_model, default_effort
		FROM subscriptions`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY position ASC, created_at ASC, name ASC"

	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}
	defer rows.Close()

	out := []store.Subscription{}
	for rows.Next() {
		p, err := scanSubscription(rows)
		if err != nil {
			return nil, fmt.Errorf("scan subscription: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateSubscription writes p over the row it was read from: when another writer
// changed the row since (its version moved on: every UPDATE of subscriptions moves it),
// nothing is written and the error is store.ErrStale (store.MutateSubscription re-reads
// and retries). Slot counts are not written here; AcquireSubscriptionSlot and
// ReleaseSubscriptionSlot own them.
func (s *SQLiteStore) UpdateSubscription(ctx context.Context, p store.Subscription) error {
	return s.updateSubscriptionAt(ctx, p, time.Now().UTC())
}

// updateSubscriptionAt is UpdateSubscription stamping the row's updated_at with now.
func (s *SQLiteStore) updateSubscriptionAt(ctx context.Context, p store.Subscription, now time.Time) error {
	p.UpdatedAt = now
	var expAt, coolAt any
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		expAt = FormatTime(*p.ExpiresAt)
	}
	if p.CooldownUntil != nil && !p.CooldownUntil.IsZero() {
		coolAt = FormatTime(*p.CooldownUntil)
	}
	refreshInt := 0
	if p.RefreshSupported {
		refreshInt = 1
	}
	res, err := s.exec(ctx, `
		UPDATE subscriptions SET
			name = ?, provider = ?, auth_type = ?, encrypted_payload = ?,
			expires_at = ?, refresh_supported = ?, status = ?,
			cooldown_until = ?, cooldown_reason = ?,
			max_concurrent_slots = ?, default_model = ?, default_effort = ?,
			updated_at = ?, version = version + 1
		WHERE id = ? AND version = ?`,
		p.Name, p.Provider, p.AuthType, p.EncryptedPayload,
		expAt, refreshInt, p.Status,
		coolAt, p.CooldownReason,
		p.MaxConcurrentSlots, p.DefaultModel, p.DefaultEffort, FormatTime(p.UpdatedAt),
		p.ID, p.Version,
	)
	if err != nil {
		if IsUnique(err) {
			return fmt.Errorf("subscription %q already exists: %w", p.Name, store.ErrConflict)
		}
		return fmt.Errorf("update subscription %q: %w", p.ID, err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var exists int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM subscriptions WHERE id = ?`, p.ID).Scan(&exists); err != nil {
		return fmt.Errorf("update subscription %q: %w", p.ID, err)
	}
	if exists == 0 {
		return store.ErrNotFound
	}
	return fmt.Errorf("update subscription %q: %w", p.ID, store.ErrStale)
}

// ReorderSubscriptions puts the subscriptions in the order of ids, which must name every
// subscription exactly once (else store.ErrConflict: the list was made from a view that
// is out of date).
func (s *SQLiteStore) ReorderSubscriptions(ctx context.Context, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reorder subscriptions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM subscriptions`).Scan(&total); err != nil {
		return fmt.Errorf("reorder subscriptions: %w", err)
	}
	if total != len(ids) {
		return fmt.Errorf("reorder subscriptions: %d named, %d exist: %w", len(ids), total, store.ErrConflict)
	}
	for i, id := range ids {
		// Negative while the rows move, so one named twice is caught: its second update
		// finds no row still at a place that is not negative.
		res, err := tx.ExecContext(ctx, `UPDATE subscriptions SET position = ?, version = version + 1 WHERE id = ? AND position >= 0`, -(i + 1), id)
		if err != nil {
			return fmt.Errorf("reorder subscriptions: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("reorder subscriptions: %q is not a subscription, or is named twice: %w", id, store.ErrConflict)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE subscriptions SET position = -position`); err != nil {
		return fmt.Errorf("reorder subscriptions: %w", err)
	}
	return tx.Commit()
}

func (s *SQLiteStore) DeleteSubscription(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `DELETE FROM subscriptions WHERE id = ? OR name = ?`, id, id)
	if err != nil {
		return fmt.Errorf("delete subscription %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// AcquireSubscriptionSlot takes one run slot of a subscription that can run (active, or
// cooling down: the hub decides when a cooling-down one is used) and has a slot free.
func (s *SQLiteStore) AcquireSubscriptionSlot(ctx context.Context, id string) (bool, error) {
	res, err := s.exec(ctx, `
		UPDATE subscriptions
		SET active_slots = active_slots + 1, updated_at = ?, version = version + 1
		WHERE id = ? AND status IN (?, ?) AND active_slots < max_concurrent_slots`,
		FormatTime(time.Now().UTC()), id, protocol.SubscriptionStatusActive, protocol.SubscriptionStatusCoolingDown,
	)
	if err != nil {
		return false, fmt.Errorf("acquire credential slot %q: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *SQLiteStore) ReleaseSubscriptionSlot(ctx context.Context, id string) error {
	_, err := s.exec(ctx, `
		UPDATE subscriptions
		SET active_slots = CASE WHEN active_slots > 0 THEN active_slots - 1 ELSE 0 END,
		    updated_at = ?, version = version + 1
		WHERE id = ?`,
		FormatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("release credential slot %q: %w", id, err)
	}
	return nil
}

func (s *SQLiteStore) ResetAllSubscriptionActiveSlots(ctx context.Context) error {
	_, err := s.exec(ctx, `UPDATE subscriptions SET active_slots = 0, version = version + 1 WHERE active_slots != 0`)
	if err != nil {
		return fmt.Errorf("reset credential active slots: %w", err)
	}
	return nil
}

func (s *SQLiteStore) RecoverExpiredSubscriptionCooldowns(ctx context.Context, now time.Time) (int64, error) {
	ts := FormatTime(now)
	res, err := s.exec(ctx, `
		UPDATE subscriptions
		SET status = ?, cooldown_until = NULL, cooldown_reason = '', updated_at = ?, version = version + 1
		WHERE status = ? AND cooldown_until IS NOT NULL AND cooldown_until <= ?`,
		protocol.SubscriptionStatusActive, ts, protocol.SubscriptionStatusCoolingDown, ts,
	)
	if err != nil {
		return 0, fmt.Errorf("recover credential cooldowns: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
