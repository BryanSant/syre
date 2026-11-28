package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

// Transfer channel keys and grants (SYR-DRQAZ).

const transferKeyCols = `worker_id, public_key, fingerprint, registered_at, rotated_at`

func scanTransferKey(sc interface{ Scan(...any) error }) (store.TransferKey, error) {
	var k store.TransferKey
	var reg string
	var rot sql.NullString
	if err := sc.Scan(&k.WorkerID, &k.PublicKey, &k.Fingerprint, &reg, &rot); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return k, store.ErrNotFound
		}
		return k, err
	}
	k.RegisteredAt, k.RotatedAt = parseTime(reg), parseTimePtr(rot)
	return k, nil
}

// SetTransferKey implements store.Store: a new key for a machine replaces its old one
// (rotated_at set) and the old one is returned.
func (s *SQLiteStore) SetTransferKey(ctx context.Context, k store.TransferKey) (*store.TransferKey, error) {
	if k.WorkerID == "" || k.PublicKey == "" || k.Fingerprint == "" {
		return nil, errors.New("a transfer key needs a machine, a key and its fingerprint")
	}
	if k.RegisteredAt.IsZero() {
		k.RegisteredAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	prev, err := scanTransferKey(tx.QueryRowContext(ctx, `SELECT `+transferKeyCols+` FROM transfer_keys WHERE worker_id = ?`, k.WorkerID))
	switch {
	case errors.Is(err, store.ErrNotFound):
		if _, err := tx.ExecContext(ctx, `INSERT INTO transfer_keys (worker_id, public_key, fingerprint, registered_at) VALUES (?, ?, ?, ?)`,
			k.WorkerID, k.PublicKey, k.Fingerprint, formatTime(k.RegisteredAt)); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	case err != nil:
		return nil, err
	}
	if prev.Fingerprint != k.Fingerprint {
		if _, err := tx.ExecContext(ctx, `UPDATE transfer_keys SET public_key = ?, fingerprint = ?, rotated_at = ? WHERE worker_id = ?`,
			k.PublicKey, k.Fingerprint, formatTime(k.RegisteredAt), k.WorkerID); err != nil {
			return nil, err
		}
	}
	return &prev, tx.Commit()
}

// GetTransferKey implements store.Store.
func (s *SQLiteStore) GetTransferKey(ctx context.Context, workerID string) (store.TransferKey, error) {
	return scanTransferKey(s.db.QueryRowContext(ctx, `SELECT `+transferKeyCols+` FROM transfer_keys WHERE worker_id = ?`, workerID))
}

// ListTransferKeys implements store.Store.
func (s *SQLiteStore) ListTransferKeys(ctx context.Context) ([]store.TransferKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+transferKeyCols+` FROM transfer_keys ORDER BY worker_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.TransferKey
	for rows.Next() {
		k, err := scanTransferKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteTransferKey implements store.Store.
func (s *SQLiteStore) DeleteTransferKey(ctx context.Context, workerID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM transfer_keys WHERE worker_id = ?`, workerID)
	return err
}

const transferGrantCols = `transfer_id, from_worker, to_worker, sender_key, kind, dest, max_bytes, issued_at, not_after, used_at, revoked_at, revoked_reason`

func scanTransferGrant(sc interface{ Scan(...any) error }) (store.TransferGrant, error) {
	var g store.TransferGrant
	var issued, notAfter string
	var used, revoked sql.NullString
	if err := sc.Scan(&g.TransferID, &g.FromWorker, &g.ToWorker, &g.SenderKey, &g.Kind, &g.Dest, &g.MaxBytes,
		&issued, &notAfter, &used, &revoked, &g.RevokedReason); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return g, store.ErrNotFound
		}
		return g, err
	}
	g.IssuedAt, g.NotAfter = parseTime(issued), parseTime(notAfter)
	g.UsedAt, g.RevokedAt = parseTimePtr(used), parseTimePtr(revoked)
	return g, nil
}

// CreateTransferGrant implements store.Store.
func (s *SQLiteStore) CreateTransferGrant(ctx context.Context, g store.TransferGrant) error {
	if g.TransferID == "" || g.FromWorker == "" || g.ToWorker == "" || g.SenderKey == "" {
		return errors.New("a transfer grant needs an id, both machines and a sender key")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM transfer_grants WHERE issued_at < ?`, formatTime(g.IssuedAt.Add(-24*time.Hour))); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO transfer_grants (transfer_id, from_worker, to_worker, sender_key, kind, dest, max_bytes, issued_at, not_after)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.TransferID, g.FromWorker, g.ToWorker, g.SenderKey, g.Kind, g.Dest, g.MaxBytes, formatTime(g.IssuedAt), formatTime(g.NotAfter))
	return err
}

// GetTransferGrant implements store.Store.
func (s *SQLiteStore) GetTransferGrant(ctx context.Context, id string) (store.TransferGrant, error) {
	return scanTransferGrant(s.db.QueryRowContext(ctx, `SELECT `+transferGrantCols+` FROM transfer_grants WHERE transfer_id = ?`, id))
}

// RedeemTransferGrant spends the grant in one statement, so it is used at most once.
func (s *SQLiteStore) RedeemTransferGrant(ctx context.Context, id, fromWorker, senderKey string, at time.Time) (store.TransferGrant, error) {
	return scanTransferGrant(s.db.QueryRowContext(ctx, `
		UPDATE transfer_grants SET used_at = ?
		WHERE transfer_id = ? AND from_worker = ? AND sender_key = ?
			AND used_at IS NULL AND revoked_at IS NULL AND not_after > ?
		RETURNING `+transferGrantCols,
		formatTime(at), id, fromWorker, senderKey, formatTime(at)))
}

// RevokeTransferGrants implements store.Store.
func (s *SQLiteStore) RevokeTransferGrants(ctx context.Context, workerID, reason string, at time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE transfer_grants SET revoked_at = ?, revoked_reason = ?
		WHERE (from_worker = ? OR to_worker = ?) AND used_at IS NULL AND revoked_at IS NULL`,
		formatTime(at), reason, workerID, workerID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
