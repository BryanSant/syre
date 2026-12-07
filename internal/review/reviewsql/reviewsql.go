// Package reviewsql is the review domain's store in the hub's SQLite database
// (internal/review). Its tables are in its own schema file (schema.sql), registered with
// the base schema; it shares the hub's connection and appends RoundDecided to the event
// outbox in the transaction that decides a round.
package reviewsql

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
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/review"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "review.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "reviews", Label: "Review rounds, comments and guides", RowBytes: 500,
		Tables: []string{"review_rounds", "review_guides", "review_seen", "review_comments"},
	}}})
}

// Store implements review.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ review.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return formatTime(t)
}

func parseTime(s sql.NullString) time.Time {
	if !s.Valid {
		return time.Time{}
	}
	t, _ := time.Parse(timeLayout, s.String) //nolint:errcheck // the column is only ever written by formatTime
	return t
}

func notFound(what string) error { return fmt.Errorf("%w: %s", review.ErrNotFound, what) }

func marshal(v any) (string, error) {
	b, err := json.Marshal(v, protocol.JSONOptions)
	return string(b), err
}

type scanner interface{ Scan(...any) error }

func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() //nolint:errcheck // a no-op after Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// --- rounds ------------------------------------------------------------------------------

const roundCols = `id, subject_kind, subject_id, project_id, issue_id, task_id, chat_id, round, reviewer, reviewer_chat_id, reviewer_agent,
	decided_by, verdict, note, heads_json, guide_id, comments, digest_json, summary, created_at, decided_at`

func scanRound(row scanner) (review.Round, error) {
	var r review.Round
	var heads, digest string
	var created, decided sql.NullString
	if err := row.Scan(&r.ID, &r.SubjectKind, &r.SubjectID, &r.ProjectID, &r.IssueID, &r.TaskID, &r.ChatID, &r.Round, &r.Reviewer, &r.ReviewerChatID,
		&r.ReviewerAgent, &r.DecidedBy, &r.Verdict, &r.Note, &heads, &r.GuideID, &r.Comments, &digest, &r.Summary, &created, &decided); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return review.Round{}, notFound("review round")
		}
		return review.Round{}, err
	}
	if err := json.Unmarshal([]byte(heads), &r.Heads); err != nil {
		return review.Round{}, fmt.Errorf("review round %s heads: %w", r.ID, err)
	}
	if r.Heads == nil {
		r.Heads = []review.Head{}
	}
	if digest != "" {
		var d protocol.RunDigest
		if err := json.Unmarshal([]byte(digest), &d, protocol.JSONOptions); err != nil {
			return review.Round{}, fmt.Errorf("review round %s digest: %w", r.ID, err)
		}
		r.Digest = &d
	}
	r.CreatedAt, r.DecidedAt = parseTime(created), parseTime(decided)
	return r, nil
}

func (s *Store) rounds(ctx context.Context, where string, args ...any) ([]review.Round, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+roundCols+` FROM review_rounds `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []review.Round
	for rows.Next() {
		r, err := scanRound(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AddRound inserts a round: numbered r.Round when set (unique per subject), else one past
// the subject's last.
func (s *Store) AddRound(ctx context.Context, r review.Round, evs ...events.Event) (review.Round, error) {
	if r.Heads == nil {
		r.Heads = []review.Head{}
	}
	heads, err := marshal(r.Heads)
	if err != nil {
		return review.Round{}, err
	}
	digest := ""
	if r.Digest != nil {
		if digest, err = marshal(r.Digest); err != nil {
			return review.Round{}, err
		}
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if r.Round <= 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(round), 0) + 1 FROM review_rounds WHERE subject_kind = ? AND subject_id = ?`,
				r.SubjectKind, r.SubjectID).Scan(&r.Round); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO review_rounds (`+roundCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.SubjectKind, r.SubjectID, r.ProjectID, r.IssueID, r.TaskID, r.ChatID, r.Round, r.Reviewer, r.ReviewerChatID, r.ReviewerAgent,
			r.DecidedBy, r.Verdict, r.Note, heads, r.GuideID, r.Comments, digest, r.Summary, formatTime(r.CreatedAt), nullTime(r.DecidedAt)); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return fmt.Errorf("%w: round %d of %s was recorded meanwhile", review.ErrConflict, r.Round, r.SubjectID)
			}
			return err
		}
		if len(evs) == 0 {
			return nil
		}
		// The event carries the round's number, known only now.
		for i, ev := range evs {
			if d, ok := ev.(review.RoundDecided); ok {
				d.Round = r.Round
				evs[i] = d
			}
		}
		return s.outbox.AppendTx(ctx, tx, evs...)
	})
	return r, err
}

// SetRoundReviewer records a pending round's reviewer chat.
func (s *Store) SetRoundReviewer(ctx context.Context, id, chatID, agent string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE review_rounds SET reviewer_chat_id = ?, reviewer_agent = ? WHERE id = ? AND verdict = 'pending'`, chatID, agent, id)
	return err
}

// DecideRound gives a pending round its verdict, with evs in the same transaction.
func (s *Store) DecideRound(ctx context.Context, id string, v review.Verdict, note string, at time.Time, evs ...events.Event) (review.Round, bool, error) {
	var changed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE review_rounds SET verdict = ?, note = ?, decided_at = ? WHERE id = ? AND verdict = 'pending'`,
			v, note, formatTime(at), id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		return s.outbox.AppendTx(ctx, tx, evs...)
	})
	if err != nil || !changed {
		return review.Round{}, false, err
	}
	r, err := scanRound(s.db.QueryRowContext(ctx, `SELECT `+roundCols+` FROM review_rounds WHERE id = ?`, id))
	return r, err == nil, err
}

// Rounds are a subject's rounds, oldest first.
func (s *Store) Rounds(ctx context.Context, kind review.SubjectKind, subjectID string) ([]review.Round, error) {
	return s.rounds(ctx, `WHERE subject_kind = ? AND subject_id = ? ORDER BY round`, kind, subjectID)
}

// RoundByReviewer is the pending round whose reviewer is chatID.
func (s *Store) RoundByReviewer(ctx context.Context, chatID string) (review.Round, error) {
	return scanRound(s.db.QueryRowContext(ctx, `SELECT `+roundCols+` FROM review_rounds WHERE reviewer_chat_id = ? AND verdict = 'pending'`, chatID))
}

// PendingRounds are every subject's pending rounds.
func (s *Store) PendingRounds(ctx context.Context) ([]review.Round, error) {
	return s.rounds(ctx, `WHERE verdict = 'pending' ORDER BY created_at`)
}

// --- guides ------------------------------------------------------------------------------

const guideCols = `id, subject_kind, subject_id, project_id, round, source, state, reviewer_chat_id, reviewer_agent, ranges_json, since_verdict,
	summary, sections_json, structured, error, created_at, finished_at`

func scanGuide(row scanner) (review.Guide, error) {
	var g review.Guide
	var ranges, sections string
	var created, finished sql.NullString
	if err := row.Scan(&g.ID, &g.SubjectKind, &g.SubjectID, &g.ProjectID, &g.Round, &g.Source, &g.State, &g.ReviewerChatID, &g.ReviewerAgent,
		&ranges, &g.SinceVerdict, &g.Summary, &sections, &g.Structured, &g.Error, &created, &finished); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return review.Guide{}, notFound("guide")
		}
		return review.Guide{}, err
	}
	if err := json.Unmarshal([]byte(ranges), &g.Ranges); err != nil {
		return review.Guide{}, fmt.Errorf("guide %s ranges: %w", g.ID, err)
	}
	if err := json.Unmarshal([]byte(sections), &g.Sections); err != nil {
		return review.Guide{}, fmt.Errorf("guide %s sections: %w", g.ID, err)
	}
	if g.Ranges == nil {
		g.Ranges = []review.Range{}
	}
	if g.Sections == nil {
		g.Sections = []review.Section{}
	}
	g.CreatedAt, g.FinishedAt = parseTime(created), parseTime(finished)
	return g, nil
}

func (s *Store) guides(ctx context.Context, where string, args ...any) ([]review.Guide, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+guideCols+` FROM review_guides `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []review.Guide
	for rows.Next() {
		g, err := scanGuide(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func guideJSON(g review.Guide) (ranges, sections string, err error) {
	if g.Ranges == nil {
		g.Ranges = []review.Range{}
	}
	if g.Sections == nil {
		g.Sections = []review.Section{}
	}
	if ranges, err = marshal(g.Ranges); err != nil {
		return "", "", err
	}
	sections, err = marshal(g.Sections)
	return ranges, sections, err
}

// AddGuide inserts a guide.
func (s *Store) AddGuide(ctx context.Context, g review.Guide) error {
	ranges, sections, err := guideJSON(g)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO review_guides (`+guideCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.SubjectKind, g.SubjectID, g.ProjectID, g.Round, g.Source, g.State, g.ReviewerChatID, g.ReviewerAgent, ranges, g.SinceVerdict,
		g.Summary, sections, g.Structured, g.Error, formatTime(g.CreatedAt), nullTime(g.FinishedAt))
	return err
}

// SetGuideReviewer records a pending guide's reviewer chat.
func (s *Store) SetGuideReviewer(ctx context.Context, id, chatID, agent string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE review_guides SET reviewer_chat_id = ?, reviewer_agent = ? WHERE id = ? AND state = 'pending'`, chatID, agent, id)
	return err
}

// FinishGuide stores a pending guide's result.
func (s *Store) FinishGuide(ctx context.Context, g review.Guide) (bool, error) {
	_, sections, err := guideJSON(g)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE review_guides SET state = ?, summary = ?, sections_json = ?, structured = ?, error = ?, finished_at = ?
		WHERE id = ? AND state = 'pending'`, g.State, g.Summary, sections, g.Structured, g.Error, nullTime(g.FinishedAt), g.ID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Guide finds a guide.
func (s *Store) Guide(ctx context.Context, id string) (review.Guide, error) {
	return scanGuide(s.db.QueryRowContext(ctx, `SELECT `+guideCols+` FROM review_guides WHERE id = ?`, id))
}

// Guides are a subject's guides, newest first.
func (s *Store) Guides(ctx context.Context, kind review.SubjectKind, subjectID string) ([]review.Guide, error) {
	return s.guides(ctx, `WHERE subject_kind = ? AND subject_id = ? ORDER BY created_at DESC, id DESC`, kind, subjectID)
}

// GuideByReviewer is the pending guide whose reviewer is chatID.
func (s *Store) GuideByReviewer(ctx context.Context, chatID string) (review.Guide, error) {
	return scanGuide(s.db.QueryRowContext(ctx, `SELECT `+guideCols+` FROM review_guides WHERE reviewer_chat_id = ? AND state = 'pending'`, chatID))
}

// PendingGuides are every subject's pending guides.
func (s *Store) PendingGuides(ctx context.Context) ([]review.Guide, error) {
	return s.guides(ctx, `WHERE state = 'pending' ORDER BY created_at`)
}

// --- seen ---------------------------------------------------------------------------------

// PutSeen records files as seen.
func (s *Store) PutSeen(ctx context.Context, seen []review.Seen) error {
	if len(seen) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range seen {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_seen (subject_kind, subject_id, reviewer, repo_id, path, project_id, blob, commit_sha, seen_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (subject_kind, subject_id, reviewer, repo_id, path) DO UPDATE SET blob = excluded.blob, commit_sha = excluded.commit_sha,
					seen_at = excluded.seen_at`,
				r.SubjectKind, r.SubjectID, r.Reviewer, r.RepoID, r.Path, r.ProjectID, r.Blob, r.Commit, formatTime(r.At)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Unsee forgets that reviewer saw a file.
func (s *Store) Unsee(ctx context.Context, kind review.SubjectKind, subjectID, reviewer, repoID, path string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM review_seen WHERE subject_kind = ? AND subject_id = ? AND reviewer = ? AND repo_id = ? AND path = ?`,
		kind, subjectID, reviewer, repoID, path)
	return err
}

// SeenBy is what reviewer has seen of a subject.
func (s *Store) SeenBy(ctx context.Context, kind review.SubjectKind, subjectID, reviewer string) ([]review.Seen, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT subject_kind, subject_id, project_id, reviewer, repo_id, path, blob, commit_sha, seen_at FROM review_seen
		WHERE subject_kind = ? AND subject_id = ? AND reviewer = ? ORDER BY repo_id, path`, kind, subjectID, reviewer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []review.Seen
	for rows.Next() {
		var r review.Seen
		var at sql.NullString
		if err := rows.Scan(&r.SubjectKind, &r.SubjectID, &r.ProjectID, &r.Reviewer, &r.RepoID, &r.Path, &r.Blob, &r.Commit, &at); err != nil {
			return nil, err
		}
		r.At = parseTime(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- comments -----------------------------------------------------------------------------

const commentCols = `id, sid, subject_kind, subject_id, project_id, repo_id, repo, path, side, line_start, line_end, commit_sha, to_sha, author, body,
	status, sent_round, created_at, updated_at`

func scanComment(row scanner) (review.Comment, error) {
	var c review.Comment
	var created, updated sql.NullString
	if err := row.Scan(&c.ID, &c.SID, &c.SubjectKind, &c.SubjectID, &c.ProjectID, &c.RepoID, &c.Repo, &c.Path, &c.Side, &c.LineStart, &c.LineEnd,
		&c.Commit, &c.To, &c.Author, &c.Body, &c.Status, &c.SentRound, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return review.Comment{}, notFound("review comment")
		}
		return review.Comment{}, err
	}
	c.CreatedAt, c.UpdatedAt = parseTime(created), parseTime(updated)
	return c, nil
}

// newSID mints a comment's short id, checked against the table.
func (s *Store) newSID(ctx context.Context) (string, error) {
	return ids.New(ids.ReviewComment, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM review_comments WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
}

// AddComment inserts a comment, minting its id and sid.
func (s *Store) AddComment(ctx context.Context, c review.Comment) (review.Comment, error) {
	sid, err := s.newSID(ctx)
	if err != nil {
		return review.Comment{}, err
	}
	c.ID, c.SID = ids.UUID(), sid
	_, err = s.db.ExecContext(ctx, `INSERT INTO review_comments (`+commentCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.SID, c.SubjectKind, c.SubjectID, c.ProjectID, c.RepoID, c.Repo, c.Path, c.Side, c.LineStart, c.LineEnd, c.Commit, c.To, c.Author, c.Body,
		c.Status, c.SentRound, formatTime(c.CreatedAt), formatTime(c.UpdatedAt))
	return c, err
}

// Comment finds a comment by id or sid.
func (s *Store) Comment(ctx context.Context, ref string) (review.Comment, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return review.Comment{}, notFound("review comment")
	}
	return scanComment(s.db.QueryRowContext(ctx, `SELECT `+commentCols+` FROM review_comments WHERE id = ? OR sid = ?`, ref, strings.ToLower(ref)))
}

// Comments are a subject's comments, oldest first.
func (s *Store) Comments(ctx context.Context, kind review.SubjectKind, subjectID string) ([]review.Comment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+commentCols+` FROM review_comments WHERE subject_kind = ? AND subject_id = ? ORDER BY created_at, id`,
		kind, subjectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() //nolint:errcheck // read-only
	var out []review.Comment
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateComment stores a comment's body, status and sent round.
func (s *Store) UpdateComment(ctx context.Context, c review.Comment) error {
	res, err := s.db.ExecContext(ctx, `UPDATE review_comments SET body = ?, status = ?, sent_round = ?, updated_at = ? WHERE id = ?`,
		c.Body, c.Status, c.SentRound, formatTime(c.UpdatedAt), c.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return err
		}
		return notFound("review comment " + c.SID)
	}
	return nil
}

// MarkSent marks open comments sent with round.
func (s *Store) MarkSent(ctx context.Context, commentIDs []string, round int, at time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, id := range commentIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE review_comments SET status = 'sent', sent_round = ?, updated_at = ? WHERE id = ? AND status = 'open'`,
				round, formatTime(at), id); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteComment deletes a comment.
func (s *Store) DeleteComment(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM review_comments WHERE id = ?`, id)
	return err
}

// --- retention ------------------------------------------------------------------------------

// DeleteProject deletes a project's rows.
func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	if projectID == "" {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, t := range []string{"review_rounds", "review_guides", "review_seen", "review_comments"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE project_id = ?`, projectID); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteRepo deletes a repo's comments and seen files.
func (s *Store) DeleteRepo(ctx context.Context, repoID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, t := range []string{"review_seen", "review_comments"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE repo_id = ?`, repoID); err != nil {
				return err
			}
		}
		return nil
	})
}
