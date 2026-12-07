// Package epicsql is the epic consolidator's store in the hub's SQLite database
// (internal/epic). Its tables are in its own schema file (schema.sql), registered with the
// base schema; it shares the hub's connection.
package epicsql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/epic"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "epic.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "epic_integration", Label: "Epic integration branches", RowBytes: 300,
		Tables: []string{"epic_branches", "epic_merges", "epic_syncs", "epic_finals"},
	}}})
}

// Store implements epic.Store.
type Store struct{ db *sql.DB }

var _ epic.Store = (*Store)(nil)

// New returns the store in db.
func New(db *sql.DB) *Store { return &Store{db: db} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) //nolint:errcheck // the column is only ever written by formatTime
	return t
}

func notFound(what string) error { return fmt.Errorf("%w: %s", epic.ErrNotFound, what) }

const branchCols = `epic_id, epic_sid, project_id, repo_id, repo, name, base_sha, tip_sha, updated_at`

func scanBranch(row interface{ Scan(...any) error }) (epic.Branch, error) {
	var b epic.Branch
	var at string
	err := row.Scan(&b.EpicID, &b.EpicSID, &b.ProjectID, &b.RepoID, &b.Repo, &b.Name, &b.Base, &b.Tip, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return epic.Branch{}, notFound("integration branch")
	}
	b.UpdatedAt = parseTime(at)
	return b, err
}

// Branch is an epic's integration branch of a repo.
func (s *Store) Branch(ctx context.Context, epicID, repoID string) (epic.Branch, error) {
	return scanBranch(s.db.QueryRowContext(ctx, `SELECT `+branchCols+` FROM epic_branches WHERE epic_id = ? AND repo_id = ?`, epicID, repoID))
}

// Branches are an epic's integration branches, by repo name.
func (s *Store) Branches(ctx context.Context, epicID string) ([]epic.Branch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+branchCols+` FROM epic_branches WHERE epic_id = ? ORDER BY repo, repo_id`, epicID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	out := []epic.Branch{}
	for rows.Next() {
		b, err := scanBranch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// RepoBranches are every epic's integration branches in a repo.
func (s *Store) RepoBranches(ctx context.Context, repoID string) ([]epic.Branch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+branchCols+` FROM epic_branches WHERE repo_id = ? ORDER BY epic_id`, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	out := []epic.Branch{}
	for rows.Next() {
		b, err := scanBranch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// PutBranch stores a branch.
func (s *Store) PutBranch(ctx context.Context, b epic.Branch) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO epic_branches (`+branchCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (epic_id, repo_id) DO UPDATE SET base_sha = excluded.base_sha, tip_sha = excluded.tip_sha, updated_at = excluded.updated_at`,
		b.EpicID, b.EpicSID, b.ProjectID, b.RepoID, b.Repo, b.Name, b.Base, b.Tip, formatTime(b.UpdatedAt))
	return err
}

const mergeCols = `id, epic_id, project_id, issue_id, issue_sid, repo_id, repo, state, head_sha, commit_sha, files_json, resolution, error, created_at, updated_at`

func scanMerge(row interface{ Scan(...any) error }) (epic.Merge, error) {
	var m epic.Merge
	var files, created, updated string
	err := row.Scan(&m.ID, &m.EpicID, &m.ProjectID, &m.IssueID, &m.IssueSID, &m.RepoID, &m.Repo, &m.State, &m.Head, &m.Commit, &files,
		&m.Resolution, &m.Error, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return epic.Merge{}, notFound("merge")
	}
	if err != nil {
		return epic.Merge{}, err
	}
	if err := json.Unmarshal([]byte(files), &m.Files); err != nil {
		return epic.Merge{}, err
	}
	m.CreatedAt, m.UpdatedAt = parseTime(created), parseTime(updated)
	return m, nil
}

// QueueMerge records a child's fan-in of a repo as pending: a new row, or the existing
// one (epic, issue, repo) pending again.
func (s *Store) QueueMerge(ctx context.Context, m epic.Merge) (epic.Merge, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO epic_merges (`+mergeCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', '', '', '[]', '', '', ?, ?)
		ON CONFLICT (epic_id, issue_id, repo_id) DO UPDATE SET state = 'pending', error = '', updated_at = excluded.updated_at
		WHERE epic_merges.state IN ('merged', 'failed', 'pending')`,
		m.ID, m.EpicID, m.ProjectID, m.IssueID, m.IssueSID, m.RepoID, m.Repo, formatTime(m.CreatedAt), formatTime(m.UpdatedAt)); err != nil {
		return epic.Merge{}, err
	}
	return scanMerge(s.db.QueryRowContext(ctx, `SELECT `+mergeCols+` FROM epic_merges WHERE epic_id = ? AND issue_id = ? AND repo_id = ?`,
		m.EpicID, m.IssueID, m.RepoID))
}

// Merges are an epic's fan-ins, oldest first.
func (s *Store) Merges(ctx context.Context, epicID string) ([]epic.Merge, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mergeCols+` FROM epic_merges WHERE epic_id = ? ORDER BY created_at, id`, epicID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	out := []epic.Merge{}
	for rows.Next() {
		m, err := scanMerge(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PutMerge stores a fan-in's state.
func (s *Store) PutMerge(ctx context.Context, m epic.Merge) error {
	files := m.Files
	if files == nil {
		files = []string{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE epic_merges SET state = ?, head_sha = ?, commit_sha = ?, files_json = ?, resolution = ?, error = ?,
		updated_at = ? WHERE id = ?`, m.State, m.Head, m.Commit, string(raw), m.Resolution, m.Error, formatTime(m.UpdatedAt), m.ID)
	return err
}

const syncCols = `id, epic_id, project_id, repo_id, repo, branch, head_sha, state, commit_sha, files_json, resolution, error, created_at, updated_at`

func scanSync(row interface{ Scan(...any) error }) (epic.Sync, error) {
	var sy epic.Sync
	var files, created, updated string
	err := row.Scan(&sy.ID, &sy.EpicID, &sy.ProjectID, &sy.RepoID, &sy.Repo, &sy.Branch, &sy.Head, &sy.State, &sy.Commit, &files,
		&sy.Resolution, &sy.Error, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return epic.Sync{}, notFound("sync")
	}
	if err != nil {
		return epic.Sync{}, err
	}
	if err := json.Unmarshal([]byte(files), &sy.Files); err != nil {
		return epic.Sync{}, err
	}
	sy.CreatedAt, sy.UpdatedAt = parseTime(created), parseTime(updated)
	return sy, nil
}

// QueueSync records a new head of the default branch for an epic's repo as pending (a
// repeat of the same head returns its row as it is) and supersedes the repo's older
// pending or failed syncs, in one transaction.
func (s *Store) QueueSync(ctx context.Context, sy epic.Sync) (epic.Sync, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return epic.Sync{}, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `INSERT INTO epic_syncs (`+syncCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', '', '[]', '', '', ?, ?)
		ON CONFLICT (epic_id, repo_id, head_sha) DO NOTHING`,
		sy.ID, sy.EpicID, sy.ProjectID, sy.RepoID, sy.Repo, sy.Branch, sy.Head, formatTime(sy.CreatedAt), formatTime(sy.UpdatedAt))
	if err != nil {
		return epic.Sync{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return epic.Sync{}, err
	}
	if n == 1 {
		if _, err := tx.ExecContext(ctx, `UPDATE epic_syncs SET state = 'superseded', updated_at = ? WHERE epic_id = ? AND repo_id = ?
			AND head_sha != ? AND state IN ('pending', 'failed')`, formatTime(sy.UpdatedAt), sy.EpicID, sy.RepoID, sy.Head); err != nil {
			return epic.Sync{}, err
		}
	}
	got, err := scanSync(tx.QueryRowContext(ctx, `SELECT `+syncCols+` FROM epic_syncs WHERE epic_id = ? AND repo_id = ? AND head_sha = ?`,
		sy.EpicID, sy.RepoID, sy.Head))
	if err != nil {
		return epic.Sync{}, err
	}
	return got, tx.Commit()
}

// Syncs are an epic's syncs, oldest first.
func (s *Store) Syncs(ctx context.Context, epicID string) ([]epic.Sync, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+syncCols+` FROM epic_syncs WHERE epic_id = ? ORDER BY created_at, id`, epicID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	out := []epic.Sync{}
	for rows.Next() {
		sy, err := scanSync(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sy)
	}
	return out, rows.Err()
}

// PutSync stores a sync's state.
func (s *Store) PutSync(ctx context.Context, sy epic.Sync) error {
	files := sy.Files
	if files == nil {
		files = []string{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE epic_syncs SET state = ?, commit_sha = ?, files_json = ?, resolution = ?, error = ?, updated_at = ?
		WHERE id = ?`, sy.State, sy.Commit, string(raw), sy.Resolution, sy.Error, formatTime(sy.UpdatedAt), sy.ID)
	return err
}

// Epics lists the epics with a fan-in not merged yet, a sync waiting for its head, or a
// final gate not passed.
func (s *Store) Epics(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT epic_id FROM epic_merges WHERE state IN ('pending', 'merged')
		UNION SELECT epic_id FROM epic_syncs WHERE state = 'pending'
		UNION SELECT epic_id FROM epic_finals WHERE state IN ('', 'gating')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Final is an epic's final gate.
func (s *Store) Final(ctx context.Context, epicID string) (epic.Final, error) {
	var f epic.Final
	var at string
	err := s.db.QueryRowContext(ctx, `SELECT epic_id, project_id, state, machine_id, task_id, failed_step, output, error, updated_at
		FROM epic_finals WHERE epic_id = ?`, epicID).Scan(&f.EpicID, &f.ProjectID, &f.State, &f.MachineID, &f.TaskID, &f.FailedStep,
		&f.Output, &f.Error, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return epic.Final{}, notFound("final gate")
	}
	f.UpdatedAt = parseTime(at)
	return f, err
}

// PutFinal stores an epic's final gate.
func (s *Store) PutFinal(ctx context.Context, f epic.Final) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO epic_finals (epic_id, project_id, state, machine_id, task_id, failed_step, output, error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (epic_id) DO UPDATE SET state = excluded.state, machine_id = excluded.machine_id,
		task_id = excluded.task_id, failed_step = excluded.failed_step, output = excluded.output, error = excluded.error,
		updated_at = excluded.updated_at`, f.EpicID, f.ProjectID, f.State, f.MachineID, f.TaskID, f.FailedStep, f.Output, f.Error,
		formatTime(f.UpdatedAt))
	return err
}

// DeleteProject forgets a project's epics.
func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	for _, q := range []string{`DELETE FROM epic_branches WHERE project_id = ?`, `DELETE FROM epic_merges WHERE project_id = ?`,
		`DELETE FROM epic_syncs WHERE project_id = ?`, `DELETE FROM epic_finals WHERE project_id = ?`} {
		if _, err := s.db.ExecContext(ctx, q, projectID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRepo forgets a repo's integration branches, fan-ins and syncs.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	for _, q := range []string{`DELETE FROM epic_branches WHERE repo_id = ?`, `DELETE FROM epic_merges WHERE repo_id = ?`,
		`DELETE FROM epic_syncs WHERE repo_id = ?`} {
		if _, err := s.db.ExecContext(ctx, q, repoID); err != nil {
			return err
		}
	}
	return nil
}
