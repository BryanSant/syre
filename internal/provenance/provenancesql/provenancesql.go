// Package provenancesql is the provenance domain's store in the hub's SQLite database
// (internal/provenance). Its tables are in its own schema file (schema.sql), registered
// with the base schema; it shares the hub's connection. Nothing compacts them.
package provenancesql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/provenance"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "provenance.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "provenance", Label: "Provenance (agent blame)", RowBytes: 400,
		Tables: []string{"provenance_merges", "provenance_hunks", "provenance_comments", "provenance_repo_settings"},
	}}})
}

// Store implements provenance.Store.
type Store struct{ db *sql.DB }

var _ provenance.Store = (*Store)(nil)

// New returns the store in db.
func New(db *sql.DB) *Store { return &Store{db: db} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func nullTime(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: formatTime(t), Valid: true}
}

func parseTime(s sql.NullString) time.Time {
	if !s.Valid {
		return time.Time{}
	}
	t, _ := time.Parse(timeLayout, s.String) //nolint:errcheck // the column is only ever written by formatTime
	return t
}

func notFound(what string) error { return fmt.Errorf("%w: %s", provenance.ErrNotFound, what) }

func marshal(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// --- merges -------------------------------------------------------------------------------

const mergeCols = `id, event_id, repo_id, project_id, commit_sha, branch, issue_id, issue_sid, issue_title, task_id, task_sid, chat_id,
	chat_sid, chats_json, agent, model, summary, decisions_json, machine_id, state, source, from_sha, to_sha, error, merged_at, recorded_at`

func scanMerge(row interface{ Scan(...any) error }) (provenance.Merge, error) {
	var m provenance.Merge
	var chats, decisions string
	var merged, recorded sql.NullString
	if err := row.Scan(&m.ID, &m.EventID, &m.RepoID, &m.ProjectID, &m.Commit, &m.Branch, &m.IssueID, &m.IssueSID, &m.IssueTitle, &m.TaskID,
		&m.TaskSID, &m.ChatID, &m.ChatSID, &chats, &m.Agent, &m.Model, &m.Summary, &decisions, &m.MachineID, &m.State, &m.Source, &m.From,
		&m.To, &m.Error, &merged, &recorded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return provenance.Merge{}, notFound("merge")
		}
		return provenance.Merge{}, err
	}
	if err := json.Unmarshal([]byte(chats), &m.Chats); err != nil {
		return provenance.Merge{}, fmt.Errorf("merge %s chats: %w", m.ID, err)
	}
	if err := json.Unmarshal([]byte(decisions), &m.Decisions); err != nil {
		return provenance.Merge{}, fmt.Errorf("merge %s decisions: %w", m.ID, err)
	}
	if m.Decisions == nil {
		m.Decisions = []provenance.Decision{}
	}
	m.MergedAt, m.RecordedAt = parseTime(merged), parseTime(recorded)
	return m, nil
}

func (s *Store) merges(ctx context.Context, where string, args ...any) ([]provenance.Merge, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mergeCols+` FROM provenance_merges `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []provenance.Merge
	for rows.Next() {
		m, err := scanMerge(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Begin records a landed merge and its review comments; one recorded already (the event,
// or the repo's commit) is returned with false.
func (s *Store) Begin(ctx context.Context, m provenance.Merge) (provenance.Merge, bool, error) {
	chats, err := marshal(append([]string{}, m.Chats...))
	if err != nil {
		return provenance.Merge{}, false, err
	}
	decisions, err := marshal(append([]provenance.Decision{}, m.Decisions...))
	if err != nil {
		return provenance.Merge{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return provenance.Merge{}, false, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `INSERT INTO provenance_merges (`+mergeCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		m.ID, m.EventID, m.RepoID, m.ProjectID, m.Commit, m.Branch, m.IssueID, m.IssueSID, m.IssueTitle, m.TaskID, m.TaskSID, m.ChatID,
		m.ChatSID, chats, m.Agent, m.Model, m.Summary, decisions, m.MachineID, m.State, m.Source, m.From, m.To, m.Error,
		formatTime(m.MergedAt), nullTime(m.RecordedAt))
	if err != nil {
		return provenance.Merge{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return provenance.Merge{}, false, err
	}
	if n == 1 {
		for _, c := range m.Comments {
			if _, err := tx.ExecContext(ctx, `INSERT INTO provenance_comments (`+commentCols+`)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				m.ID, c.ID, c.SID, m.RepoID, c.Path, c.Side, c.LineStart, c.LineEnd, c.Commit, c.Start, c.End, c.Author, c.Body, c.Round, c.Status,
				formatTime(c.At)); err != nil {
				return provenance.Merge{}, false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return provenance.Merge{}, false, err
		}
		got, err := s.Merge(ctx, m.ID)
		return got, err == nil, err
	}
	if err := tx.Commit(); err != nil {
		return provenance.Merge{}, false, err
	}
	got, err := scanMerge(s.db.QueryRowContext(ctx, `SELECT `+mergeCols+` FROM provenance_merges
		WHERE (event_id = ? AND event_id != 0) OR (repo_id = ? AND commit_sha = ? AND commit_sha != '') LIMIT 1`, m.EventID, m.RepoID, m.Commit))
	return got, false, err
}

// Merge finds a merge by id.
func (s *Store) Merge(ctx context.Context, id string) (provenance.Merge, error) {
	return scanMerge(s.db.QueryRowContext(ctx, `SELECT `+mergeCols+` FROM provenance_merges WHERE id = ?`, id))
}

// Pending lists pending merges of a machine ("" any) that landed before before (zero: any).
func (s *Store) Pending(ctx context.Context, machineID string, before time.Time) ([]provenance.Merge, error) {
	cut := "9999"
	if !before.IsZero() {
		cut = formatTime(before)
	}
	return s.merges(ctx, `WHERE state = 'pending' AND (? = '' OR machine_id = ?) AND merged_at < ? ORDER BY merged_at`, machineID, machineID, cut)
}

// Record stores a pending merge's hunks and marks it recorded.
func (s *Store) Record(ctx context.Context, m provenance.Merge, hunks []provenance.Hunk) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE provenance_merges SET state = 'recorded', source = ?, from_sha = ?, to_sha = ?, error = '',
		recorded_at = ? WHERE id = ? AND state = 'pending'`, m.Source, m.From, m.To, nullTime(m.RecordedAt), m.ID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM provenance_hunks WHERE merge_id = ?`, m.ID); err != nil {
		return false, err
	}
	for _, c := range m.Comments {
		if _, err := tx.ExecContext(ctx, `UPDATE provenance_comments SET start_line = ?, end_line = ? WHERE merge_id = ? AND comment_id = ?`,
			c.Start, c.End, m.ID, c.ID); err != nil {
			return false, err
		}
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO provenance_hunks (merge_id, repo_id, path, start_line, line_count, chat_id, chat_sid, seq,
		turn_id, agent, model, prompt, hunk_hash, lines_json, before_json, after_json, merged_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = stmt.Close() }() //nolint:errcheck // closed with the transaction
	for _, h := range hunks {
		lines, err := marshal(append([]string{}, h.Lines...))
		if err != nil {
			return false, err
		}
		before, err := marshal(append([]string{}, h.Before...))
		if err != nil {
			return false, err
		}
		after, err := marshal(append([]string{}, h.After...))
		if err != nil {
			return false, err
		}
		if _, err := stmt.ExecContext(ctx, m.ID, m.RepoID, h.Path, h.Start, h.Count, h.ChatID, h.ChatSID, h.Seq, h.TurnID, h.Agent, h.Model,
			h.Prompt, h.Hash, lines, before, after, formatTime(m.MergedAt)); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// Fail marks a pending merge failed.
func (s *Store) Fail(ctx context.Context, id, why string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE provenance_merges SET state = 'failed', error = ? WHERE id = ? AND state = 'pending'`, why, id)
	return err
}

// ByCommit is the merge of a repo's commit.
func (s *Store) ByCommit(ctx context.Context, repoID, commit string) (provenance.Merge, error) {
	if commit == "" {
		return provenance.Merge{}, notFound("merge")
	}
	return scanMerge(s.db.QueryRowContext(ctx, `SELECT `+mergeCols+` FROM provenance_merges WHERE repo_id = ? AND commit_sha = ?`, repoID, commit))
}

// ByWork are a repo's recorded merges of an issue (by sid), else of a chat (by sid),
// newest first.
func (s *Store) ByWork(ctx context.Context, repoID, issueSID, chatSID string, limit int) ([]provenance.Merge, error) {
	if issueSID != "" {
		return s.merges(ctx, `WHERE repo_id = ? AND issue_sid = ? AND state = 'recorded' ORDER BY merged_at DESC LIMIT ?`, repoID, issueSID, limit)
	}
	if chatSID == "" {
		return nil, nil
	}
	return s.merges(ctx, `WHERE repo_id = ? AND chat_sid = ? AND state = 'recorded' ORDER BY merged_at DESC LIMIT ?`, repoID, chatSID, limit)
}

// Latest is a repo's newest recorded merge with a commit.
func (s *Store) Latest(ctx context.Context, repoID string) (provenance.Merge, error) {
	return scanMerge(s.db.QueryRowContext(ctx, `SELECT `+mergeCols+` FROM provenance_merges
		WHERE repo_id = ? AND state = 'recorded' AND source = 'commit' ORDER BY merged_at DESC LIMIT 1`, repoID))
}

// --- hunks ------------------------------------------------------------------------------

const hunkCols = `id, merge_id, repo_id, path, start_line, line_count, chat_id, chat_sid, seq, turn_id, agent, model, prompt, hunk_hash,
	lines_json, before_json, after_json, merged_at`

func (s *Store) hunks(ctx context.Context, where string, args ...any) ([]provenance.Hunk, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+hunkCols+` FROM provenance_hunks `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []provenance.Hunk
	for rows.Next() {
		var h provenance.Hunk
		var lines, before, after string
		var merged sql.NullString
		if err := rows.Scan(&h.ID, &h.MergeID, &h.RepoID, &h.Path, &h.Start, &h.Count, &h.ChatID, &h.ChatSID, &h.Seq, &h.TurnID, &h.Agent,
			&h.Model, &h.Prompt, &h.Hash, &lines, &before, &after, &merged); err != nil {
			return nil, err
		}
		for _, f := range []struct {
			raw string
			to  *[]string
		}{{lines, &h.Lines}, {before, &h.Before}, {after, &h.After}} {
			if err := json.Unmarshal([]byte(f.raw), f.to); err != nil {
				return nil, fmt.Errorf("hunk %d fingerprints: %w", h.ID, err)
			}
		}
		h.MergedAt = parseTime(merged)
		out = append(out, h)
	}
	return out, rows.Err()
}

// Hunks are a merge's hunks of a file ("": every file), by path and line.
func (s *Store) Hunks(ctx context.Context, mergeID, path string) ([]provenance.Hunk, error) {
	if path == "" {
		return s.hunks(ctx, `WHERE merge_id = ? ORDER BY path, start_line`, mergeID)
	}
	return s.hunks(ctx, `WHERE merge_id = ? AND path = ? ORDER BY start_line`, mergeID, path)
}

// PathHunks are up to limit hunks of a repo's file, newest merge first.
func (s *Store) PathHunks(ctx context.Context, repoID, path string, limit int) ([]provenance.Hunk, error) {
	return s.hunks(ctx, `WHERE repo_id = ? AND path = ? ORDER BY merged_at DESC, id LIMIT ?`, repoID, path, limit)
}

// --- review comments -----------------------------------------------------------------------

const commentCols = `merge_id, comment_id, comment_sid, repo_id, path, side, line_start, line_end, commit_sha, start_line, end_line, author,
	body, round, status, created_at`

// Comments are a merge's review comments of a file ("": every file), oldest first.
func (s *Store) Comments(ctx context.Context, mergeID, path string) ([]provenance.ReviewComment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+commentCols+` FROM provenance_comments WHERE merge_id = ? AND (? = '' OR path = ?)
		ORDER BY created_at, comment_id`, mergeID, path, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []provenance.ReviewComment
	for rows.Next() {
		var c provenance.ReviewComment
		var merge, at string
		if err := rows.Scan(&merge, &c.ID, &c.SID, &c.RepoID, &c.Path, &c.Side, &c.LineStart, &c.LineEnd, &c.Commit, &c.Start, &c.End, &c.Author,
			&c.Body, &c.Round, &c.Status, &at); err != nil {
			return nil, err
		}
		c.At = parseTime(sql.NullString{String: at, Valid: true})
		out = append(out, c)
	}
	return out, rows.Err()
}

// --- deletion -------------------------------------------------------------------------------

// DeleteRepo deletes a repo's merges (their hunks with them) and settings.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM provenance_merges WHERE repo_id = ?`, repoID)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM provenance_hunks WHERE repo_id = ?`, repoID); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM provenance_comments WHERE repo_id = ?`, repoID); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM provenance_repo_settings WHERE repo_id = ?`, repoID); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteProject deletes a project's merges (their hunks with them).
func (s *Store) DeleteProject(ctx context.Context, projectID string) (int64, error) {
	if projectID == "" {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `DELETE FROM provenance_hunks WHERE merge_id IN (SELECT id FROM provenance_merges WHERE project_id = ?)`, projectID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM provenance_comments WHERE merge_id IN (SELECT id FROM provenance_merges WHERE project_id = ?)`, projectID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM provenance_merges WHERE project_id = ?`, projectID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// --- settings ------------------------------------------------------------------------------

// RepoSettings is a repo's settings (trailers on when none are stored).
func (s *Store) RepoSettings(ctx context.Context, repoID string) (provenance.RepoSettings, error) {
	set := provenance.RepoSettings{RepoID: repoID, Trailers: true}
	err := s.db.QueryRowContext(ctx, `SELECT trailers FROM provenance_repo_settings WHERE repo_id = ?`, repoID).Scan(&set.Trailers)
	if errors.Is(err, sql.ErrNoRows) {
		return set, nil
	}
	return set, err
}

// SetRepoSettings stores a repo's settings.
func (s *Store) SetRepoSettings(ctx context.Context, set provenance.RepoSettings) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO provenance_repo_settings (repo_id, trailers) VALUES (?, ?)
		ON CONFLICT (repo_id) DO UPDATE SET trailers = excluded.trailers`, set.RepoID, set.Trailers)
	return err
}
