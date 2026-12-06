// Package incidentsql is the incident domain's store in the hub's SQLite database
// (internal/incident). Its tables are in its own schema file (schema.sql), registered
// with the base schema so every hub database has them; it shares the hub's connection
// and appends the domain's events to the event outbox in the transaction that makes them
// true.
package incidentsql

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/incident"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

// StorageKind is the Settings → Storage line the domain's tables make up.
const StorageKind = "incidents"

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "incident.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: StorageKind, Label: "Incidents", RowBytes: 2000,
		Tables: []string{"incidents", "incident_machines", "incident_timeline", "incident_fixes"},
	}}})
}

// keepTimeline is how many timeline entries an incident keeps.
const keepTimeline = 200

// Store implements incident.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ incident.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) // written by formatTime: a zero time means the column was empty
	return t
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func scanNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// rollback abandons tx: deferred by every transaction, it does nothing once Commit ran
// (the error it then returns, sql.ErrTxDone, says only that).
func rollback(tx *sql.Tx) {
	_ = tx.Rollback() // nothing to report: committed already, or the change is abandoned
}

const cols = `id, sid, fingerprint, project_id, environment_id, environment, service, repo_id, kind, signature, state, count, opens,
	detail, log_tail, interval_ms, flapping, release_id, release_sid, machine_id, issue_id, issue_ref, decision, rolled_back_id,
	rolled_back_sid, rollback_id, rollback_sid, responded, first_seen, last_seen, opened_at, green_since, resolved_at, updated_at`

type scanner interface{ Scan(dest ...any) error }

func scan(r scanner) (incident.Incident, error) {
	var (
		i                                      incident.Incident
		kind, state, decision                  string
		flapping                               int
		firstSeen, lastSeen, openedAt, updated string
		green, resolved                        sql.NullString
	)
	err := r.Scan(&i.ID, &i.SID, &i.Fingerprint, &i.ProjectID, &i.EnvironmentID, &i.Environment, &i.Service, &i.RepoID, &kind,
		&i.Signature, &state, &i.Count, &i.Opens, &i.Detail, &i.LogTail, &i.IntervalMS, &flapping, &i.ReleaseID, &i.ReleaseSID,
		&i.MachineID, &i.IssueID, &i.IssueRef, &decision, &i.RolledBackID, &i.RolledBackSID, &i.RollbackID, &i.RollbackSID,
		&i.Responded, &firstSeen, &lastSeen, &openedAt, &green, &resolved, &updated)
	if err != nil {
		return i, err
	}
	i.Kind, i.State, i.Decision, i.Flapping = protocol.CheckKind(kind), incident.State(state), incident.Decision(decision), flapping != 0
	i.FirstSeen, i.LastSeen, i.OpenedAt, i.UpdatedAt = parseTime(firstSeen), parseTime(lastSeen), parseTime(openedAt), parseTime(updated)
	i.GreenSince, i.ResolvedAt = scanNullTime(green), scanNullTime(resolved)
	return i, nil
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", incident.ErrNotFound, what)
	}
	return err
}

// Get returns an incident.
func (s *Store) Get(ctx context.Context, id string) (incident.Incident, error) {
	i, err := scan(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM incidents WHERE id = ?`, id))
	return i, notFound(err, "incident "+id)
}

// Resolve returns the id of the incident ref names (its id or sid).
func (s *Store) Resolve(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no incident named", incident.ErrNotFound)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if kind, _, ok := ids.Parse(ref); ok {
		if kind != ids.Incident {
			return "", fmt.Errorf("%w: incident %s", incident.ErrNotFound, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM incidents WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, "incident "+ref)
}

// ByFingerprint returns the incident of a fingerprint.
func (s *Store) ByFingerprint(ctx context.Context, fp string) (incident.Incident, error) {
	i, err := scan(s.db.QueryRowContext(ctx, `SELECT `+cols+` FROM incidents WHERE fingerprint = ?`, fp))
	return i, notFound(err, "incident with fingerprint "+fp)
}

// ByIssue returns the incidents that filed issueID.
func (s *Store) ByIssue(ctx context.Context, issueID string) ([]incident.Incident, error) {
	return s.query(ctx, `SELECT `+cols+` FROM incidents WHERE issue_id = ? ORDER BY opened_at DESC`, issueID)
}

// List returns incidents, newest opened first.
func (s *Store) List(ctx context.Context, f incident.Filter) ([]incident.Incident, error) {
	var (
		where []string
		args  []any
	)
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.EnvironmentID != "" {
		where, args = append(where, "environment_id = ?"), append(args, f.EnvironmentID)
	}
	if len(f.States) > 0 {
		marks := make([]string, len(f.States))
		for i, st := range f.States {
			marks[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "state IN ("+strings.Join(marks, ",")+")")
	}
	q := `SELECT ` + cols + ` FROM incidents`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` ORDER BY opened_at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	return s.query(ctx, q, args...)
}

func (s *Store) query(ctx context.Context, q string, args ...any) ([]incident.Incident, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []incident.Incident
	for rows.Next() {
		i, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// newSID mints an incident's short id.
func (s *Store) newSID(ctx context.Context) (string, error) {
	return ids.New(ids.Incident, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM incidents WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
}

// Create inserts an incident with its first machine report, timeline entry and events.
func (s *Store) Create(ctx context.Context, inc incident.Incident, m incident.MachineState, entry incident.TimelineEntry,
	evs func(incident.Incident) []incident.Event) (incident.Incident, error) {
	if inc.ID == "" {
		inc.ID = ids.UUID()
	}
	if inc.SID == "" {
		sid, err := s.newSID(ctx)
		if err != nil {
			return inc, err
		}
		inc.SID = sid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return inc, err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, `INSERT INTO incidents (`+cols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		values(inc)...); err != nil {
		return inc, err
	}
	if err := putMachine(ctx, tx, inc.ID, m); err != nil {
		return inc, err
	}
	if err := appendTimeline(ctx, tx, inc.ID, []incident.TimelineEntry{entry}); err != nil {
		return inc, err
	}
	if evs != nil {
		if err := s.appendEvents(ctx, tx, evs(inc)); err != nil {
			return inc, err
		}
	}
	return inc, tx.Commit()
}

func values(i incident.Incident) []any {
	return []any{i.ID, i.SID, i.Fingerprint, i.ProjectID, i.EnvironmentID, i.Environment, i.Service, i.RepoID, string(i.Kind), i.Signature,
		string(i.State), i.Count, i.Opens, i.Detail, i.LogTail, i.IntervalMS, boolInt(i.Flapping), i.ReleaseID, i.ReleaseSID, i.MachineID,
		i.IssueID, i.IssueRef, string(i.Decision), i.RolledBackID, i.RolledBackSID, i.RollbackID, i.RollbackSID, i.Responded,
		formatTime(i.FirstSeen), formatTime(i.LastSeen), formatTime(i.OpenedAt), nullTime(i.GreenSince), nullTime(i.ResolvedAt),
		formatTime(i.UpdatedAt)}
}

// Update replaces an incident's row and records a machine's report, timeline entries
// and events in one transaction.
func (s *Store) Update(ctx context.Context, inc incident.Incident, m *incident.MachineState, entries []incident.TimelineEntry, evs ...incident.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, `UPDATE incidents SET repo_id = ?, state = ?, count = ?, opens = ?, detail = ?, log_tail = ?,
		interval_ms = ?, flapping = ?, release_id = ?, release_sid = ?, machine_id = ?, issue_id = ?, issue_ref = ?, decision = ?,
		rolled_back_id = ?, rolled_back_sid = ?, rollback_id = ?, rollback_sid = ?, responded = ?, last_seen = ?, opened_at = ?,
		green_since = ?, resolved_at = ?, updated_at = ? WHERE id = ?`,
		inc.RepoID, string(inc.State), inc.Count, inc.Opens, inc.Detail, inc.LogTail, inc.IntervalMS, boolInt(inc.Flapping), inc.ReleaseID,
		inc.ReleaseSID, inc.MachineID, inc.IssueID, inc.IssueRef, string(inc.Decision), inc.RolledBackID, inc.RolledBackSID, inc.RollbackID,
		inc.RollbackSID, inc.Responded, formatTime(inc.LastSeen), formatTime(inc.OpenedAt), nullTime(inc.GreenSince),
		nullTime(inc.ResolvedAt), formatTime(inc.UpdatedAt), inc.ID); err != nil {
		return err
	}
	if m != nil {
		if err := putMachine(ctx, tx, inc.ID, *m); err != nil {
			return err
		}
	}
	if err := appendTimeline(ctx, tx, inc.ID, entries); err != nil {
		return err
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return err
	}
	return tx.Commit()
}

func putMachine(ctx context.Context, tx *sql.Tx, id string, m incident.MachineState) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO incident_machines (incident_id, machine_id, state, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (incident_id, machine_id) DO UPDATE SET state = excluded.state, at = excluded.at`,
		id, m.MachineID, string(m.State), formatTime(m.At))
	return err
}

func appendTimeline(ctx context.Context, tx *sql.Tx, id string, entries []incident.TimelineEntry) error {
	if len(entries) == 0 {
		return nil
	}
	var seq int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM incident_timeline WHERE incident_id = ?`, id).Scan(&seq); err != nil {
		return err
	}
	for _, e := range entries {
		seq++
		if _, err := tx.ExecContext(ctx, `INSERT INTO incident_timeline (incident_id, seq, at, kind, note) VALUES (?, ?, ?, ?, ?)`,
			id, seq, formatTime(e.At), string(e.Kind), e.Note); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM incident_timeline WHERE incident_id = ? AND seq <= ?`, id, seq-keepTimeline)
	return err
}

// appendEvents records the domain's events in tx.
func (s *Store) appendEvents(ctx context.Context, tx *sql.Tx, evs []incident.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if s.outbox == nil {
		return errors.New("the incident store has no event outbox")
	}
	out := make([]events.Event, len(evs))
	for i, ev := range evs {
		out[i] = ev
	}
	return s.outbox.AppendTx(ctx, tx, out...)
}

// Machines returns how each machine last reported an incident.
func (s *Store) Machines(ctx context.Context, id string) ([]incident.MachineState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT machine_id, state, at FROM incident_machines WHERE incident_id = ? ORDER BY machine_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []incident.MachineState
	for rows.Next() {
		var m incident.MachineState
		var state, at string
		if err := rows.Scan(&m.MachineID, &state, &at); err != nil {
			return nil, err
		}
		m.State, m.At = protocol.CheckState(state), parseTime(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Timeline returns an incident's latest entries, oldest first.
func (s *Store) Timeline(ctx context.Context, id string, limit int) ([]incident.TimelineEntry, error) {
	if limit <= 0 {
		limit = keepTimeline
	}
	rows, err := s.db.QueryContext(ctx, `SELECT at, kind, note FROM (SELECT seq, at, kind, note FROM incident_timeline
		WHERE incident_id = ? ORDER BY seq DESC LIMIT ?) ORDER BY seq`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []incident.TimelineEntry
	for rows.Next() {
		var e incident.TimelineEntry
		var at, kind string
		if err := rows.Scan(&at, &kind, &e.Note); err != nil {
			return nil, err
		}
		e.At, e.Kind = parseTime(at), incident.TimelineKind(kind)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AddFix records a merge that delivered an incident's issue.
func (s *Store) AddFix(ctx context.Context, id string, f incident.Fix) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO incident_fixes (incident_id, repo_id, sha, landed_at) VALUES (?, ?, ?, ?)
		ON CONFLICT DO NOTHING`, id, f.RepoID, f.SHA, formatTime(f.LandedAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Fixes returns the merges that claim to fix an incident, oldest first.
func (s *Store) Fixes(ctx context.Context, id string) ([]incident.Fix, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo_id, sha, landed_at FROM incident_fixes WHERE incident_id = ? ORDER BY landed_at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []incident.Fix
	for rows.Next() {
		var f incident.Fix
		var at string
		if err := rows.Scan(&f.RepoID, &f.SHA, &at); err != nil {
			return nil, err
		}
		f.LandedAt = parseTime(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteProject deletes a project's incidents (their machines, timelines and fixes
// cascade).
// Delete deletes incidents by id, with their machines, timelines and fixes.
func (s *Store) Delete(ctx context.Context, ids []string) (int, error) {
	n := 0
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 200)]
		ids = ids[len(batch):]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM incidents WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+`)`, args...)
		if err != nil {
			return n, err
		}
		k, err := res.RowsAffected()
		if err != nil {
			return n, err
		}
		n += int(k)
	}
	return n, nil
}

func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM incidents WHERE project_id = ?`, projectID)
	return err
}
