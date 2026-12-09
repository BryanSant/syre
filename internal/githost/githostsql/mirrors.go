package githostsql

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

const mirrorCols = `repo_id, machine_id, state, sync_id, bundle, wanted_json, head, synced_json, path, error, requested_at, synced_at`

func scanMirror(row interface{ Scan(...any) error }) (githost.Mirror, error) {
	var m githost.Mirror
	var wanted, synced string
	var requested, syncedAt sql.NullString
	if err := row.Scan(&m.RepoID, &m.MachineID, &m.State, &m.SyncID, &m.Bundle, &wanted, &m.Head, &synced, &m.Path, &m.Error,
		&requested, &syncedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return githost.Mirror{}, fmt.Errorf("%w: mirror", githost.ErrNotFound)
		}
		return githost.Mirror{}, err
	}
	m.Wanted, m.Synced = githost.Refs{}, githost.Refs{}
	if err := json.Unmarshal([]byte(wanted), &m.Wanted); err != nil {
		return githost.Mirror{}, fmt.Errorf("mirror of %s: %w", m.RepoID, err)
	}
	if err := json.Unmarshal([]byte(synced), &m.Synced); err != nil {
		return githost.Mirror{}, fmt.Errorf("mirror of %s: %w", m.RepoID, err)
	}
	if requested.Valid {
		m.RequestedAt = sqlite.ParseTime(requested.String)
	}
	if syncedAt.Valid {
		m.SyncedAt = sqlite.ParseTime(syncedAt.String)
	}
	return m, nil
}

func refsJSON(refs githost.Refs) (string, error) {
	if refs == nil {
		refs = githost.Refs{}
	}
	raw, err := json.Marshal(refs, json.Deterministic(true))
	return string(raw), err
}

// GetMirror returns a hosted repo's mirror.
func (s *Store) GetMirror(ctx context.Context, repoID string) (githost.Mirror, error) {
	return scanMirror(s.db.QueryRowContext(ctx, `SELECT `+mirrorCols+` FROM hosted_repo_mirrors WHERE repo_id = ?`, repoID))
}

// ListMirrors lists the mirrors.
func (s *Store) ListMirrors(ctx context.Context) ([]githost.Mirror, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mirrorCols+` FROM hosted_repo_mirrors ORDER BY repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []githost.Mirror
	for rows.Next() {
		m, err := scanMirror(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetMirror mirrors a repo to a machine: the same machine keeps what it confirmed,
// another starts from nothing.
func (s *Store) SetMirror(ctx context.Context, repoID, machineID string) error {
	now := sqlite.FormatTime(time.Now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosted_repo_mirrors (repo_id, machine_id, state, updated_at) VALUES (?, ?, 'pending', ?)
		ON CONFLICT (repo_id) DO UPDATE SET
		  synced_json = CASE WHEN machine_id = excluded.machine_id THEN synced_json ELSE '{}' END,
		  path        = CASE WHEN machine_id = excluded.machine_id THEN path ELSE '' END,
		  synced_at   = CASE WHEN machine_id = excluded.machine_id THEN synced_at ELSE NULL END,
		  machine_id = excluded.machine_id, state = 'pending', sync_id = '', bundle = '', wanted_json = '{}', error = '',
		  updated_at = excluded.updated_at`, repoID, machineID, now)
	if err != nil && isForeignKey(err) {
		return fmt.Errorf("%w: hosted repo %s", githost.ErrNotFound, repoID)
	}
	return err
}

// DeleteMirror stops mirroring a repo.
func (s *Store) DeleteMirror(ctx context.Context, repoID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hosted_repo_mirrors WHERE repo_id = ?`, repoID)
	return err
}

// RequestMirror records a sync asked for.
func (s *Store) RequestMirror(ctx context.Context, repoID string, req githost.MirrorRequest) error {
	wanted, err := refsJSON(req.Wanted)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE hosted_repo_mirrors SET state = 'pending', sync_id = ?, bundle = ?, wanted_json = ?, head = ?,
		error = '', requested_at = ?, updated_at = ? WHERE repo_id = ?`,
		req.SyncID, req.Bundle, wanted, req.Head, sqlite.FormatTime(req.At), sqlite.FormatTime(time.Now()), repoID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: mirror of %s", githost.ErrNotFound, repoID)
	}
	return nil
}

// FinishMirror records how a sync ended, unless another replaced it.
func (s *Store) FinishMirror(ctx context.Context, repoID, syncID string, r githost.MirrorResult) error {
	q := `UPDATE hosted_repo_mirrors SET state = ?, error = ?, path = CASE WHEN ? = '' THEN path ELSE ? END, updated_at = ?`
	args := []any{r.State, r.Error, r.Path, r.Path, sqlite.FormatTime(time.Now())}
	if r.Synced != nil {
		synced, err := refsJSON(r.Synced)
		if err != nil {
			return err
		}
		q += `, synced_json = ?`
		args = append(args, synced)
	}
	if r.State == githost.MirrorSynced {
		q += `, synced_at = ?`
		args = append(args, sqlite.FormatTime(r.At))
	}
	q += ` WHERE repo_id = ? AND sync_id = ?`
	args = append(args, repoID, syncID)
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

func isForeignKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY")
}
