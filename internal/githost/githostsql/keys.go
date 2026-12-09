package githostsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

const keyCols = `id, name, public_key, fingerprint, added_by, created_at, last_used_at`

func scanKey(row interface{ Scan(...any) error }) (githost.SSHKey, error) {
	var k githost.SSHKey
	var created string
	var used sql.NullString
	if err := row.Scan(&k.ID, &k.Name, &k.PublicKey, &k.Fingerprint, &k.AddedBy, &created, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return githost.SSHKey{}, fmt.Errorf("%w: ssh key", githost.ErrNotFound)
		}
		return githost.SSHKey{}, err
	}
	k.CreatedAt = sqlite.ParseTime(created)
	if used.Valid {
		k.LastUsedAt = sqlite.ParseTime(used.String)
	}
	return k, nil
}

// AddSSHKey records a person's key.
func (s *Store) AddSSHKey(ctx context.Context, k githost.SSHKey) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO git_ssh_keys (id, name, public_key, fingerprint, added_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		k.ID, k.Name, k.PublicKey, k.Fingerprint, k.AddedBy, sqlite.FormatTime(k.CreatedAt))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("%w: this key was added already", githost.ErrInvalid)
	}
	return err
}

// GetSSHKey returns a key by id.
func (s *Store) GetSSHKey(ctx context.Context, id string) (githost.SSHKey, error) {
	return scanKey(s.db.QueryRowContext(ctx, `SELECT `+keyCols+` FROM git_ssh_keys WHERE id = ?`, id))
}

// ListSSHKeys lists the keys, oldest first.
func (s *Store) ListSSHKeys(ctx context.Context) ([]githost.SSHKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keyCols+` FROM git_ssh_keys ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []githost.SSHKey{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteSSHKey removes a key.
func (s *Store) DeleteSSHKey(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM git_ssh_keys WHERE id = ?`, id)
	return err
}

// SSHKeyByFingerprint finds a key by its fingerprint.
func (s *Store) SSHKeyByFingerprint(ctx context.Context, fingerprint string) (githost.SSHKey, error) {
	return scanKey(s.db.QueryRowContext(ctx, `SELECT `+keyCols+` FROM git_ssh_keys WHERE fingerprint = ?`, fingerprint))
}

// TouchSSHKey records a key's use.
func (s *Store) TouchSSHKey(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE git_ssh_keys SET last_used_at = ? WHERE id = ?`, sqlite.FormatTime(at), id)
	return err
}
