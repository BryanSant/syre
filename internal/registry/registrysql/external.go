package registrysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/registry"
)

// The external registries' credentials, push targets and pushes (registry.ExternalStore).

var _ registry.ExternalStore = (*Store)(nil)

func nullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func timeOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const credCols = `host, kind, username, access_key_id, region, client_email, from_environment, sealed, last_error, last_used_at, created_at, updated_at`

func scanCredential(row interface{ Scan(...any) error }) (registry.ExternalRecord, error) {
	var (
		r                registry.ExternalRecord
		kind, cr, up     string
		env              int
		used             sql.NullString
		lastErr, regionS string
	)
	if err := row.Scan(&r.Host, &kind, &r.Username, &r.AccessKeyID, &regionS, &r.ClientEmail, &env, &r.Sealed, &lastErr, &used, &cr, &up); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, notFound("external registry credential")
		}
		return r, err
	}
	r.Kind, r.Region, r.FromEnvironment, r.LastError = registry.CredentialKind(kind), regionS, env != 0, lastErr
	r.HasSecret, r.LastUsedAt, r.CreatedAt, r.UpdatedAt = r.Sealed != "", nullTime(used), parseTime(cr), parseTime(up)
	return r, nil
}

func (s *Store) PutExternal(ctx context.Context, r registry.ExternalRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO registry_credentials (`+credCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (host) DO UPDATE SET kind = excluded.kind, username = excluded.username, access_key_id = excluded.access_key_id,
		region = excluded.region, client_email = excluded.client_email, from_environment = excluded.from_environment,
		sealed = excluded.sealed, last_error = excluded.last_error, updated_at = excluded.updated_at`,
		r.Host, string(r.Kind), r.Username, r.AccessKeyID, r.Region, r.ClientEmail, boolInt(r.FromEnvironment), r.Sealed, r.LastError,
		timeOrNull(r.LastUsedAt), formatTime(r.CreatedAt), formatTime(r.UpdatedAt))
	return err
}

func (s *Store) GetExternal(ctx context.Context, host string) (registry.ExternalRecord, error) {
	return scanCredential(s.db.QueryRowContext(ctx, `SELECT `+credCols+` FROM registry_credentials WHERE host = ?`, host))
}

func (s *Store) ListExternals(ctx context.Context) ([]registry.ExternalRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+credCols+` FROM registry_credentials ORDER BY host`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.ExternalRecord
	for rows.Next() {
		r, err := scanCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteExternal(ctx context.Context, host string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_credentials WHERE host = ?`, host)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return notFound("external registry credential " + host)
	}
	return nil
}

func (s *Store) NoteExternal(ctx context.Context, host, lastError string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE registry_credentials SET last_error = ?, last_used_at = ? WHERE host = ?`, lastError, formatTime(at), host)
	return err
}

// --- push targets ---------------------------------------------------------------------

const targetCols = `id, project_id, image, repository, created_by, created_at`

func scanTarget(row interface{ Scan(...any) error }) (registry.PushTarget, error) {
	var t registry.PushTarget
	var created string
	if err := row.Scan(&t.ID, &t.ProjectID, &t.Image, &t.Repository, &t.CreatedBy, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return t, notFound("push target")
		}
		return t, err
	}
	t.CreatedAt = parseTime(created)
	return t, nil
}

func (s *Store) CreatePushTarget(ctx context.Context, t registry.PushTarget) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO registry_push_targets (`+targetCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
		t.ID, t.ProjectID, t.Image, t.Repository, t.CreatedBy, formatTime(t.CreatedAt))
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return fmt.Errorf("%w: the project pushes %s to %s already", registry.ErrInvalid, t.Image, t.Repository)
	}
	return err
}

func (s *Store) GetPushTarget(ctx context.Context, id string) (registry.PushTarget, error) {
	return scanTarget(s.db.QueryRowContext(ctx, `SELECT `+targetCols+` FROM registry_push_targets WHERE id = ?`, id))
}

func (s *Store) ListPushTargets(ctx context.Context, projectID string) ([]registry.PushTarget, error) {
	q, args := `SELECT `+targetCols+` FROM registry_push_targets`, []any{}
	if projectID != "" {
		q, args = q+` WHERE project_id = ?`, append(args, projectID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY image, repository`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.PushTarget
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) DeletePushTarget(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registry_push_targets WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return notFound("push target " + id)
	}
	return nil
}

func (s *Store) DeleteProjectExternal(ctx context.Context, projectID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM registry_push_targets WHERE project_id = ?`, projectID)
	return err
}

// --- pushes -----------------------------------------------------------------------------

const pushCols = `id, target_id, project_id, run_id, run_sid, image, commit_sha, digest, media_type, size, destination, state, attempts,
	next_at, error, created_at, updated_at, finished_at`

func scanPush(row interface{ Scan(...any) error }) (registry.ImagePush, error) {
	var (
		p                    registry.ImagePush
		state, next, cr, upd string
		fin                  sql.NullString
	)
	if err := row.Scan(&p.ID, &p.TargetID, &p.ProjectID, &p.RunID, &p.RunSID, &p.Image, &p.Commit, &p.Digest, &p.MediaType, &p.Size,
		&p.Destination, &state, &p.Attempts, &next, &p.Error, &cr, &upd, &fin); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return p, notFound("push")
		}
		return p, err
	}
	p.State, p.NextAt, p.CreatedAt, p.UpdatedAt, p.FinishedAt = registry.PushState(state), parseTime(next), parseTime(cr), parseTime(upd), nullTime(fin)
	return p, nil
}

func (s *Store) QueuePush(ctx context.Context, p registry.ImagePush) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO registry_pushes (`+pushCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (target_id, run_id) DO NOTHING`,
		p.ID, p.TargetID, p.ProjectID, p.RunID, p.RunSID, p.Image, p.Commit, p.Digest, p.MediaType, p.Size, p.Destination, string(p.State),
		p.Attempts, formatTime(p.NextAt), p.Error, formatTime(p.CreatedAt), formatTime(p.UpdatedAt), timeOrNull(p.FinishedAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) DuePushes(ctx context.Context, now time.Time, limit int) ([]registry.ImagePush, error) {
	return s.pushes(ctx, `WHERE state = ? AND next_at <= ? ORDER BY next_at, created_at LIMIT ?`, string(registry.PushQueued), formatTime(now), limit)
}

func (s *Store) UpdatePush(ctx context.Context, p registry.ImagePush) error {
	res, err := s.db.ExecContext(ctx, `UPDATE registry_pushes SET state = ?, attempts = ?, next_at = ?, error = ?, updated_at = ?, finished_at = ?
		WHERE id = ?`, string(p.State), p.Attempts, formatTime(p.NextAt), p.Error, formatTime(p.UpdatedAt), timeOrNull(p.FinishedAt), p.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return notFound("push " + p.ID)
	}
	return nil
}

func (s *Store) GetPush(ctx context.Context, id string) (registry.ImagePush, error) {
	ps, err := s.pushes(ctx, `WHERE id = ?`, id)
	if err != nil {
		return registry.ImagePush{}, err
	}
	if len(ps) == 0 {
		return registry.ImagePush{}, notFound("push " + id)
	}
	return ps[0], nil
}

func (s *Store) ListPushes(ctx context.Context, f registry.ImagePushFilter) ([]registry.ImagePush, error) {
	var where []string
	var args []any
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.TargetID != "" {
		where, args = append(where, "target_id = ?"), append(args, f.TargetID)
	}
	q := ""
	if len(where) > 0 {
		q = `WHERE ` + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	return s.pushes(ctx, q+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, append(args, limit)...)
}

func (s *Store) RequeuePushing(ctx context.Context, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE registry_pushes SET state = ?, next_at = ?, updated_at = ? WHERE state = ?`,
		string(registry.PushQueued), formatTime(at), formatTime(at), string(registry.PushPushing))
	return err
}

func (s *Store) pushes(ctx context.Context, tail string, args ...any) ([]registry.ImagePush, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pushCols+` FROM registry_pushes `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []registry.ImagePush
	for rows.Next() {
		p, err := scanPush(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
