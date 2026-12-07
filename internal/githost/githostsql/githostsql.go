// Package githostsql is the git host's store in the hub's SQLite database
// (internal/githost). Its table is in its own schema file (schema.sql), registered with
// the base schema; it shares the hub's connection and appends RefsUpdated to the event
// outbox in the transaction that records a repo's new refs.
package githostsql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/githost"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "githost.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "hosted_repos", Label: "Hosted repos", RowBytes: 400, Tables: []string{"hosted_repos", "git_ssh_keys", "hosted_repo_mirrors", "remote_heads"},
	}}})
}

// Store implements githost.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ githost.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) //nolint:errcheck // the column is only ever written by formatTime
	return t
}

const cols = `repo_id, project_id, dir, created_at`

func scan(row interface{ Scan(...any) error }) (githost.Repo, error) {
	var r githost.Repo
	var created string
	if err := row.Scan(&r.RepoID, &r.ProjectID, &r.Dir, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return githost.Repo{}, fmt.Errorf("%w: hosted repo", githost.ErrNotFound)
		}
		return githost.Repo{}, err
	}
	r.CreatedAt = parseTime(created)
	return r, nil
}

// Create records a hosted repo.
func (s *Store) Create(ctx context.Context, r githost.Repo) error {
	now := formatTime(r.CreatedAt)
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosted_repos (`+cols+`, refs_json, updated_at) VALUES (?, ?, ?, ?, '{}', ?)`,
		r.RepoID, r.ProjectID, r.Dir, now, now)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("%w: repo %s is hosted already", githost.ErrInvalid, r.RepoID)
	}
	return err
}

// Get returns a hosted repo.
func (s *Store) Get(ctx context.Context, repoID string) (githost.Repo, error) {
	return scan(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM hosted_repos WHERE repo_id = ?`, repoID))
}

// List lists the hosted repos, oldest first.
func (s *Store) List(ctx context.Context) ([]githost.Repo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cols+` FROM hosted_repos ORDER BY created_at, repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []githost.Repo
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Delete forgets a hosted repo.
func (s *Store) Delete(ctx context.Context, repoID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM hosted_repos WHERE repo_id = ?`, repoID)
	return err
}

// Refs are the refs last recorded for a repo.
func (s *Store) Refs(ctx context.Context, repoID string) (githost.Refs, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT refs_json FROM hosted_repos WHERE repo_id = ?`, repoID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: hosted repo %s", githost.ErrNotFound, repoID)
		}
		return nil, err
	}
	refs := githost.Refs{}
	if err := json.Unmarshal([]byte(raw), &refs); err != nil {
		return nil, fmt.Errorf("refs of hosted repo %s: %w", repoID, err)
	}
	return refs, nil
}

// RecordRefs records a repo's refs and appends evs, in one transaction.
func (s *Store) RecordRefs(ctx context.Context, repoID string, refs githost.Refs, evs ...events.Event) error {
	if refs == nil {
		refs = githost.Refs{}
	}
	raw, err := json.Marshal(refs, json.Deterministic(true))
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE hosted_repos SET refs_json = ?, updated_at = ? WHERE repo_id = ?`,
		string(raw), formatTime(time.Now()), repoID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: hosted repo %s", githost.ErrNotFound, repoID)
	}
	if len(evs) > 0 {
		if s.outbox == nil {
			return errors.New("the git host's store has no event outbox")
		}
		if err := s.outbox.AppendTx(ctx, tx, evs...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- polled heads -------------------------------------------------------------------

const remoteHeadCols = `repo_id, branch, sha, failures, error, checked_at, next_at, changed_at`

func scanRemoteHead(sc interface{ Scan(...any) error }) (githost.RemoteHead, error) {
	var (
		h                      githost.RemoteHead
		checked, next, changed string
	)
	if err := sc.Scan(&h.RepoID, &h.Branch, &h.SHA, &h.Failures, &h.Error, &checked, &next, &changed); err != nil {
		return h, err
	}
	h.CheckedAt, h.NextAt, h.ChangedAt = parseTime(checked), parseTime(next), parseTime(changed)
	return h, nil
}

// RemoteHead is what the hub last read of a polled repo.
func (s *Store) RemoteHead(ctx context.Context, repoID string) (githost.RemoteHead, error) {
	h, err := scanRemoteHead(s.db.QueryRowContext(ctx, `SELECT `+remoteHeadCols+` FROM remote_heads WHERE repo_id = ?`, repoID))
	if errors.Is(err, sql.ErrNoRows) {
		return h, fmt.Errorf("%w: polled head of %s", githost.ErrNotFound, repoID)
	}
	return h, err
}

// ListRemoteHeads lists every polled repo's head.
func (s *Store) ListRemoteHeads(ctx context.Context) ([]githost.RemoteHead, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+remoteHeadCols+` FROM remote_heads ORDER BY repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []githost.RemoteHead
	for rows.Next() {
		h, err := scanRemoteHead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// PutRemoteHead records a polled repo's head and evs, in one transaction.
func (s *Store) PutRemoteHead(ctx context.Context, h githost.RemoteHead, evs ...events.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO remote_heads (`+remoteHeadCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo_id) DO UPDATE SET branch = excluded.branch, sha = excluded.sha, failures = excluded.failures,
		error = excluded.error, checked_at = excluded.checked_at, next_at = excluded.next_at, changed_at = excluded.changed_at`,
		h.RepoID, h.Branch, h.SHA, h.Failures, h.Error, formatTime(h.CheckedAt), formatTime(h.NextAt), formatTime(h.ChangedAt)); err != nil {
		return err
	}
	if len(evs) > 0 {
		if s.outbox == nil {
			return errors.New("the git host's store has no event outbox")
		}
		if err := s.outbox.AppendTx(ctx, tx, evs...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteRemoteHead forgets a polled repo.
func (s *Store) DeleteRemoteHead(ctx context.Context, repoID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM remote_heads WHERE repo_id = ?`, repoID)
	return err
}
