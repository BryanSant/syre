// Package snapshotsql is the snapshot domain's store in the hub's SQLite database
// (internal/snapshot). Its tables are in its own schema file (schema.sql), registered
// with the base schema; it shares the hub's connection and appends TurnSnapshotted to
// the event outbox in the transaction that stores a turn.
package snapshotsql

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
	"github.com/BryanSant/syre/internal/gitutil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "snapshot.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "turn_snapshots", Label: "Turn snapshots", RowBytes: 700,
		Tables: []string{"turn_snapshots", "snapshot_chats", "snapshot_forks", "snapshot_preambles", "snapshot_repo_settings"},
	}}})
}

// Store implements snapshot.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ snapshot.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s sql.NullString) time.Time {
	if !s.Valid {
		return time.Time{}
	}
	t, _ := time.Parse(timeLayout, s.String) //nolint:errcheck // the column is only ever written by formatTime
	return t
}

func notFound(what string) error { return fmt.Errorf("%w: %s", snapshot.ErrNotFound, what) }

// --- chats ------------------------------------------------------------------------------

const chatCols = `chat_id, chat_sid, project_id, issue_id, machine_id, next_seq, checkouts_json, delivered_at, created_at`

func scanChat(row interface{ Scan(...any) error }) (snapshot.Chat, error) {
	var c snapshot.Chat
	var delivered, created sql.NullString
	var checkouts string
	if err := row.Scan(&c.ID, &c.SID, &c.ProjectID, &c.IssueID, &c.MachineID, &c.NextSeq, &checkouts, &delivered, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot.Chat{}, notFound("chat")
		}
		return snapshot.Chat{}, err
	}
	if err := json.Unmarshal([]byte(checkouts), &c.Checkouts); err != nil {
		return snapshot.Chat{}, err
	}
	c.DeliveredAt, c.CreatedAt = parseTime(delivered), parseTime(created)
	return c, nil
}

// BeginTurn records the chat and hands out its next turn number.
func (s *Store) BeginTurn(ctx context.Context, c snapshot.Chat) (int, error) {
	var seq int
	err := s.db.QueryRowContext(ctx, `INSERT INTO snapshot_chats (`+chatCols+`) VALUES (?, ?, ?, ?, ?, 2, '[]', NULL, ?)
		ON CONFLICT (chat_id) DO UPDATE SET next_seq = next_seq + 1, project_id = excluded.project_id,
			issue_id = excluded.issue_id, machine_id = excluded.machine_id
		RETURNING next_seq - 1`, c.ID, c.SID, c.ProjectID, c.IssueID, c.MachineID, formatTime(c.CreatedAt)).Scan(&seq)
	return seq, err
}

// SetCheckouts records the chat (made when it is new) with the checkouts Syre restored for
// it, its machine and issue kept up to date.
func (s *Store) SetCheckouts(ctx context.Context, c snapshot.Chat, repos []protocol.SnapshotRepo) error {
	if repos == nil {
		repos = []protocol.SnapshotRepo{}
	}
	raw, err := json.Marshal(repos)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO snapshot_chats (`+chatCols+`) VALUES (?, ?, ?, ?, ?, 1, ?, NULL, ?)
		ON CONFLICT (chat_id) DO UPDATE SET checkouts_json = excluded.checkouts_json, project_id = excluded.project_id,
			issue_id = excluded.issue_id, machine_id = excluded.machine_id`,
		c.ID, c.SID, c.ProjectID, c.IssueID, c.MachineID, string(raw), formatTime(c.CreatedAt))
	return err
}

// Chat finds a recorded chat by id or sid.
func (s *Store) Chat(ctx context.Context, ref string) (snapshot.Chat, error) {
	return scanChat(s.db.QueryRowContext(ctx, `SELECT `+chatCols+` FROM snapshot_chats WHERE chat_id = ? OR chat_sid = ?`, ref, ref))
}

// ProjectChats lists a project's recorded chats.
func (s *Store) ProjectChats(ctx context.Context, projectID string) ([]snapshot.Chat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+chatCols+` FROM snapshot_chats WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []snapshot.Chat
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Delivered starts the retention clock of an issue's chats, once.
func (s *Store) Delivered(ctx context.Context, issueID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE snapshot_chats SET delivered_at = ? WHERE issue_id = ? AND delivered_at IS NULL`, formatTime(at), issueID)
	return err
}

// --- turn rows ----------------------------------------------------------------------

const rowCols = `t.id, t.chat_id, c.chat_sid, t.turn_id, t.seq, t.repo_id, t.repo, t.machine_id, t.checkout, t.worktree, t.base_sha,
	t.before_sha, t.before_head, t.after_sha, t.after_head, t.state, t.error, t.files_changed, t.insertions, t.deletions,
	t.files_json, t.skipped_json, t.pull_id, t.bundle, t.created_at, t.stored_at`

const rowFrom = ` FROM turn_snapshots t JOIN snapshot_chats c ON c.chat_id = t.chat_id `

func scanRow(row interface{ Scan(...any) error }) (snapshot.Snapshot, error) {
	var r snapshot.Snapshot
	var files, skipped string
	var created, stored sql.NullString
	if err := row.Scan(&r.ID, &r.ChatID, &r.ChatSID, &r.TurnID, &r.Seq, &r.RepoID, &r.Repo, &r.MachineID, &r.Checkout, &r.Worktree, &r.Base,
		&r.Before, &r.BeforeHead, &r.After, &r.AfterHead, &r.State, &r.Error, &r.Stats.FilesChanged, &r.Stats.Insertions, &r.Stats.Deletions,
		&files, &skipped, &r.PullID, &r.Bundle, &created, &stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot.Snapshot{}, notFound("turn snapshot")
		}
		return snapshot.Snapshot{}, err
	}
	if err := json.Unmarshal([]byte(files), &r.Files); err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("turn snapshot %s files: %w", r.ID, err)
	}
	if err := json.Unmarshal([]byte(skipped), &r.Skipped); err != nil {
		return snapshot.Snapshot{}, fmt.Errorf("turn snapshot %s skipped files: %w", r.ID, err)
	}
	r.CreatedAt, r.StoredAt = parseTime(created), parseTime(stored)
	return r, nil
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]snapshot.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+rowCols+rowFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []snapshot.Snapshot
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Record inserts a turn's rows, leaving rows already there as they are.
func (s *Store) Record(ctx context.Context, rows []snapshot.Snapshot) ([]snapshot.Snapshot, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	for _, r := range rows {
		skipped := r.Skipped
		if skipped == nil {
			skipped = []protocol.SnapshotSkip{}
		}
		raw, err := json.Marshal(skipped)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_snapshots (id, chat_id, turn_id, seq, repo_id, repo, machine_id, checkout, worktree,
			base_sha, before_sha, before_head, after_sha, after_head, state, error, skipped_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (chat_id, seq, repo_id) DO NOTHING`,
			r.ID, r.ChatID, r.TurnID, r.Seq, r.RepoID, r.Repo, r.MachineID, r.Checkout, r.Worktree, r.Base, r.Before, r.BeforeHead,
			r.After, r.AfterHead, r.State, r.Error, string(raw), formatTime(r.CreatedAt)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.query(ctx, `WHERE t.chat_id = ? AND t.seq = ? ORDER BY t.repo, t.repo_id`, rows[0].ChatID, rows[0].Seq)
}

// Get returns a row.
func (s *Store) Get(ctx context.Context, id string) (snapshot.Snapshot, error) {
	return scanRow(s.db.QueryRowContext(ctx, `SELECT `+rowCols+rowFrom+`WHERE t.id = ?`, id))
}

// List is a chat's rows by seq, then repo.
func (s *Store) List(ctx context.Context, chatID string) ([]snapshot.Snapshot, error) {
	return s.query(ctx, `WHERE t.chat_id = ? ORDER BY t.seq, t.repo, t.repo_id`, chatID)
}

// Pending lists the pending rows of a machine ("" every machine).
func (s *Store) Pending(ctx context.Context, machineID string) ([]snapshot.Snapshot, error) {
	if machineID == "" {
		return s.query(ctx, `WHERE t.state = 'pending' ORDER BY t.created_at`)
	}
	return s.query(ctx, `WHERE t.state = 'pending' AND t.machine_id = ? ORDER BY t.created_at`, machineID)
}

// ByPull is the row a pull was asked for.
func (s *Store) ByPull(ctx context.Context, pullID string) (snapshot.Snapshot, error) {
	if pullID == "" {
		return snapshot.Snapshot{}, notFound("pull")
	}
	return scanRow(s.db.QueryRowContext(ctx, `SELECT `+rowCols+rowFrom+`WHERE t.pull_id = ?`, pullID))
}

// SetPull records the pull asked for a pending row and its bundle.
func (s *Store) SetPull(ctx context.Context, id, pullID, bundle string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turn_snapshots SET pull_id = ?, bundle = ? WHERE id = ? AND state = 'pending'`, pullID, bundle, id)
	return err
}

// Stored marks a pending row stored, with evs in the same transaction.
func (s *Store) Stored(ctx context.Context, id string, stats gitutil.DiffStats, files []gitutil.FileChange, at time.Time, evs ...events.Event) (bool, error) {
	if files == nil {
		files = []gitutil.FileChange{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE turn_snapshots SET state = 'stored', error = '', files_changed = ?, insertions = ?, deletions = ?,
		files_json = ?, stored_at = ?, bundle = '' WHERE id = ? AND state = 'pending'`,
		stats.FilesChanged, stats.Insertions, stats.Deletions, string(raw), formatTime(at), id)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := s.outbox.AppendTx(ctx, tx, evs...); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Fail marks a pending row failed.
func (s *Store) Fail(ctx context.Context, id, why string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE turn_snapshots SET state = 'failed', error = ?, bundle = '' WHERE id = ? AND state = 'pending'`, why, id)
	return err
}

// Expired lists up to limit rows of chats delivered before cutoff.
func (s *Store) Expired(ctx context.Context, cutoff time.Time, limit int) ([]snapshot.Snapshot, error) {
	return s.query(ctx, `WHERE c.delivered_at IS NOT NULL AND c.delivered_at < ? ORDER BY c.delivered_at, t.seq LIMIT ?`, formatTime(cutoff), limit)
}

// DeleteRows deletes rows by id.
func (s *Store) DeleteRows(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM turn_snapshots WHERE id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
	return err
}

// DeleteChat deletes a chat's record, rows and fork, returning the rows.
func (s *Store) DeleteChat(ctx context.Context, chatID string) ([]snapshot.Snapshot, error) {
	rows, err := s.List(ctx, chatID)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	for _, q := range []string{`DELETE FROM turn_snapshots WHERE chat_id = ?`, `DELETE FROM snapshot_chats WHERE chat_id = ?`, `DELETE FROM snapshot_forks WHERE chat_id = ?`,
		`DELETE FROM snapshot_preambles WHERE chat_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, chatID); err != nil {
			return nil, err
		}
	}
	return rows, tx.Commit()
}

// DeleteRepo deletes a repo's rows and settings.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	for _, q := range []string{`DELETE FROM turn_snapshots WHERE repo_id = ?`, `DELETE FROM snapshot_repo_settings WHERE repo_id = ?`} {
		if _, err := tx.ExecContext(ctx, q, repoID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- forks ------------------------------------------------------------------------------

// PutFork records a fork.
func (s *Store) PutFork(ctx context.Context, f snapshot.Fork) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO snapshot_forks (chat_id, from_chat_id, from_seq, machine_id, native, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, f.ChatID, f.FromChatID, f.FromSeq, f.MachineID, f.Native, formatTime(f.CreatedAt))
	return err
}

// Fork finds a fork by its chat.
func (s *Store) Fork(ctx context.Context, chatID string) (snapshot.Fork, error) {
	var f snapshot.Fork
	var created sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT chat_id, from_chat_id, from_seq, machine_id, native, created_at
		FROM snapshot_forks WHERE chat_id = ?`, chatID).Scan(&f.ChatID, &f.FromChatID, &f.FromSeq, &f.MachineID, &f.Native, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshot.Fork{}, notFound("fork")
	}
	if err != nil {
		return snapshot.Fork{}, err
	}
	f.CreatedAt = parseTime(created)
	return f, nil
}

// --- preambles --------------------------------------------------------------------------

// PutPreamble keeps a history for a chat's next prompt, replacing one not taken yet.
func (s *Store) PutPreamble(ctx context.Context, chatID, preamble string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO snapshot_preambles (chat_id, preamble, created_at) VALUES (?, ?, ?)
		ON CONFLICT (chat_id) DO UPDATE SET preamble = excluded.preamble, created_at = excluded.created_at`, chatID, preamble, formatTime(at))
	return err
}

// TakePreamble returns a chat's history for its next prompt once and forgets it.
func (s *Store) TakePreamble(ctx context.Context, chatID string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	var p string
	err = tx.QueryRowContext(ctx, `SELECT preamble FROM snapshot_preambles WHERE chat_id = ?`, chatID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound("preamble")
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM snapshot_preambles WHERE chat_id = ?`, chatID); err != nil {
		return "", err
	}
	return p, tx.Commit()
}

// --- settings -------------------------------------------------------------------------

// RepoSettings is a repo's settings (the defaults when none are stored).
func (s *Store) RepoSettings(ctx context.Context, repoID string) (snapshot.RepoSettings, error) {
	set := snapshot.RepoSettings{RepoID: repoID}
	err := s.db.QueryRowContext(ctx, `SELECT direct FROM snapshot_repo_settings WHERE repo_id = ?`, repoID).Scan(&set.Direct)
	if errors.Is(err, sql.ErrNoRows) {
		return set, nil
	}
	return set, err
}

// SetRepoSettings stores a repo's settings.
func (s *Store) SetRepoSettings(ctx context.Context, set snapshot.RepoSettings) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO snapshot_repo_settings (repo_id, direct) VALUES (?, ?)
		ON CONFLICT (repo_id) DO UPDATE SET direct = excluded.direct`, set.RepoID, set.Direct)
	return err
}
