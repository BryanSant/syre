// Package maintenancesql is the maintenance domain's store in the hub's SQLite database
// (internal/maintenance). Its tables are in its own schema file (schema.sql), registered
// with the base schema; it shares the hub's connection and appends the domain's events
// to the event outbox in the transaction that makes them true.
package maintenancesql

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
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

// StorageKind is the Settings → Storage line the domain's tables make up.
const StorageKind = "maintenance"

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "maintenance.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: StorageKind, Label: "Maintenance", RowBytes: 600,
		Tables: []string{"maintenance_schedules", "maintenance_results"},
	}}})
}

// Store implements maintenance.Store.
type Store struct {
	db     *sql.DB
	outbox *eventsql.Outbox
}

var _ maintenance.Store = (*Store)(nil)

// New returns the store in db, appending events to outbox.
func New(db *sql.DB, outbox *eventsql.Outbox) *Store { return &Store{db: db, outbox: outbox} }

const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) // written by formatTime: a zero time means the column was empty
	return t
}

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

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", maintenance.ErrNotFound, what)
	}
	return err
}

func affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func duplicate(s maintenance.Schedule) error {
	return fmt.Errorf("%w: the project has a %s check of %q on this machine already", maintenance.ErrConflict, s.Kind, s.Subject)
}

func toJSON(v any) string {
	b, err := json.Marshal(v, protocol.JSONOptions)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func fromJSON[T any](s string) T {
	var v T
	if s != "" {
		_ = json.Unmarshal([]byte(s), &v, protocol.JSONOptions) // written by toJSON: a bad value reads as empty
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func rollback(tx *sql.Tx) {
	_ = tx.Rollback() // nothing to report: committed already, or the change is abandoned
}

func (s *Store) appendEvents(ctx context.Context, tx *sql.Tx, evs []maintenance.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if s.outbox == nil {
		return errors.New("the maintenance store has no event outbox")
	}
	out := make([]events.Event, len(evs))
	for i, ev := range evs {
		out[i] = ev
	}
	return s.outbox.AppendTx(ctx, tx, out...)
}

// --- schedules ------------------------------------------------------------------------

const schedCols = `id, sid, project_id, kind, machine_id, subject, params_json, interval_ms, enabled, next_due_at, verdict, summary,
	last_run_at, tripped_at, level, count, trips, responded, issue_id, issue_ref, decision, created_by, created_at, updated_at`

func scanSchedule(sc interface{ Scan(...any) error }) (maintenance.Schedule, error) {
	var (
		m                           maintenance.Schedule
		params, due, created, upd   string
		enabled                     int
		lastRun, tripped            sql.NullString
		kind, verdict, level, decis string
	)
	if err := sc.Scan(&m.ID, &m.SID, &m.ProjectID, &kind, &m.MachineID, &m.Subject, &params, &m.IntervalMS, &enabled, &due, &verdict,
		&m.Summary, &lastRun, &tripped, &level, &m.Count, &m.Trips, &m.Responded, &m.IssueID, &m.IssueRef, &decis, &m.CreatedBy,
		&created, &upd); err != nil {
		return m, notFound(err, "maintenance schedule")
	}
	m.Kind, m.Verdict, m.Level, m.Decision = protocol.MaintenanceKind(kind), maintenance.Verdict(verdict), maintenance.Verdict(level),
		maintenance.Decision(decis)
	m.Params = fromJSON[maintenance.Params](params)
	m.Enabled, m.NextDue, m.CreatedAt, m.UpdatedAt = enabled != 0, parseTime(due), parseTime(created), parseTime(upd)
	m.LastRunAt, m.TrippedAt = nullTime(lastRun), nullTime(tripped)
	return m, nil
}

func scheduleArgs(m maintenance.Schedule) []any {
	return []any{m.ID, m.SID, m.ProjectID, string(m.Kind), m.MachineID, m.Subject, toJSON(m.Params), m.IntervalMS, boolInt(m.Enabled),
		formatTime(m.NextDue), string(m.Verdict), m.Summary, timeOrNull(m.LastRunAt), timeOrNull(m.TrippedAt), string(m.Level), m.Count,
		m.Trips, m.Responded, m.IssueID, m.IssueRef, string(m.Decision), m.CreatedBy, formatTime(m.CreatedAt), formatTime(m.UpdatedAt)}
}

// CreateSchedule inserts a schedule, minting its id and sid.
func (s *Store) CreateSchedule(ctx context.Context, m maintenance.Schedule) (maintenance.Schedule, error) {
	m.ID = ids.UUID()
	sid, err := ids.New(ids.MaintenanceSchedule, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM maintenance_schedules WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
	if err != nil {
		return m, err
	}
	m.SID = sid
	_, err = s.db.ExecContext(ctx, `INSERT INTO maintenance_schedules (`+schedCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, scheduleArgs(m)...)
	if isUnique(err) {
		return m, duplicate(m)
	}
	return m, err
}

// GetSchedule returns a schedule.
func (s *Store) GetSchedule(ctx context.Context, id string) (maintenance.Schedule, error) {
	return scanSchedule(s.db.QueryRowContext(ctx, `SELECT `+schedCols+` FROM maintenance_schedules WHERE id = ?`, id))
}

// ResolveSchedule returns the id of the schedule ref names (its id or sid).
func (s *Store) ResolveSchedule(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no maintenance schedule named", maintenance.ErrNotFound)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if kind, _, ok := ids.Parse(ref); ok {
		if kind != ids.MaintenanceSchedule {
			return "", fmt.Errorf("%w: maintenance schedule %s", maintenance.ErrNotFound, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM maintenance_schedules WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, "maintenance schedule "+ref)
}

// ListSchedules returns schedules, oldest created first.
func (s *Store) ListSchedules(ctx context.Context, f maintenance.Filter) ([]maintenance.Schedule, error) {
	var where []string
	var args []any
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.MachineID != "" {
		where, args = append(where, "machine_id = ?"), append(args, f.MachineID)
	}
	if !f.Due.IsZero() {
		where, args = append(where, "enabled = 1 AND next_due_at <= ?"), append(args, formatTime(f.Due))
	}
	if len(f.Verdicts) > 0 {
		ph := make([]string, len(f.Verdicts))
		for i, v := range f.Verdicts {
			ph[i] = "?"
			args = append(args, string(v))
		}
		where = append(where, "verdict IN ("+strings.Join(ph, ", ")+")")
	}
	q := `SELECT ` + schedCols + ` FROM maintenance_schedules`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []maintenance.Schedule
	for rows.Next() {
		m, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const updateSchedule = `UPDATE maintenance_schedules SET machine_id = ?, subject = ?, params_json = ?, interval_ms = ?, enabled = ?,
	next_due_at = ?, verdict = ?, summary = ?, last_run_at = ?, tripped_at = ?, level = ?, count = ?, trips = ?, responded = ?,
	issue_id = ?, issue_ref = ?, decision = ?, updated_at = ? WHERE id = ?`

func updateArgs(m maintenance.Schedule) []any {
	return []any{m.MachineID, m.Subject, toJSON(m.Params), m.IntervalMS, boolInt(m.Enabled), formatTime(m.NextDue), string(m.Verdict),
		m.Summary, timeOrNull(m.LastRunAt), timeOrNull(m.TrippedAt), string(m.Level), m.Count, m.Trips, m.Responded, m.IssueID,
		m.IssueRef, string(m.Decision), formatTime(m.UpdatedAt), m.ID}
}

// UpdateSchedule replaces a schedule's row and records evs, in one transaction.
func (s *Store) UpdateSchedule(ctx context.Context, m maintenance.Schedule, evs ...maintenance.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	ok, err := affected(tx.ExecContext(ctx, updateSchedule, updateArgs(m)...))
	if isUnique(err) {
		return duplicate(m)
	}
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: maintenance schedule %s", maintenance.ErrNotFound, m.SID)
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSchedule deletes a schedule and its results.
func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM maintenance_schedules WHERE id = ?`, id)
	return err
}

// --- runs ------------------------------------------------------------------------------

const resultCols = `id, schedule_id, project_id, kind, machine_id, state, verdict, summary, measure_json, error, created_at, observed_at, finished_at`

func scanResult(sc interface{ Scan(...any) error }) (maintenance.Result, error) {
	var (
		r                             maintenance.Result
		kind, state, verdict, measure string
		created                       string
		observed, finished            sql.NullString
	)
	if err := sc.Scan(&r.ID, &r.ScheduleID, &r.ProjectID, &kind, &r.MachineID, &state, &verdict, &r.Summary, &measure, &r.Error,
		&created, &observed, &finished); err != nil {
		return r, notFound(err, "maintenance run")
	}
	r.Kind, r.State, r.Verdict = protocol.MaintenanceKind(kind), maintenance.RunState(state), maintenance.Verdict(verdict)
	r.Measure = fromJSON[protocol.MaintenanceMeasure](measure)
	r.CreatedAt, r.ObservedAt, r.FinishedAt = parseTime(created), nullTime(observed), nullTime(finished)
	return r, nil
}

// StartRun moves a due schedule to next and inserts r, once.
func (s *Store) StartRun(ctx context.Context, r maintenance.Result, scheduleID string, due, next time.Time) (maintenance.Result, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, false, err
	}
	defer rollback(tx)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE maintenance_schedules SET next_due_at = ? WHERE id = ? AND next_due_at = ?`,
		formatTime(next), scheduleID, formatTime(due)))
	if err != nil || !ok {
		return r, false, err
	}
	r.ID, r.ScheduleID = ids.UUID(), scheduleID
	if _, err := tx.ExecContext(ctx, `INSERT INTO maintenance_results (`+resultCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ScheduleID, r.ProjectID, string(r.Kind), r.MachineID, string(r.State), string(r.Verdict), r.Summary, toJSON(r.Measure),
		r.Error, formatTime(r.CreatedAt), timeOrNull(r.ObservedAt), timeOrNull(r.FinishedAt)); err != nil {
		return r, false, err
	}
	return r, true, tx.Commit()
}

// Defer moves a due schedule to next without a run.
func (s *Store) Defer(ctx context.Context, scheduleID string, due, next time.Time) (bool, error) {
	return affected(s.db.ExecContext(ctx, `UPDATE maintenance_schedules SET next_due_at = ? WHERE id = ? AND next_due_at = ?`,
		formatTime(next), scheduleID, formatTime(due)))
}

// GetResult returns a result.
func (s *Store) GetResult(ctx context.Context, id string) (maintenance.Result, error) {
	return scanResult(s.db.QueryRowContext(ctx, `SELECT `+resultCols+` FROM maintenance_results WHERE id = ?`, id))
}

// Pending returns pending results, of a schedule and of a machine when named, oldest first.
func (s *Store) Pending(ctx context.Context, scheduleID, machineID string) ([]maintenance.Result, error) {
	q := `SELECT ` + resultCols + ` FROM maintenance_results WHERE state = ?`
	args := []any{string(maintenance.RunPending)}
	if scheduleID != "" {
		q, args = q+` AND schedule_id = ?`, append(args, scheduleID)
	}
	if machineID != "" {
		q, args = q+` AND machine_id = ?`, append(args, machineID)
	}
	return s.results(ctx, q+` ORDER BY created_at, rowid`, args...)
}

func (s *Store) results(ctx context.Context, q string, args ...any) ([]maintenance.Result, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []maintenance.Result
	for rows.Next() {
		r, err := scanResult(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FinishRun records a pending result's end and its schedule's new state, once.
func (s *Store) FinishRun(ctx context.Context, r maintenance.Result, m maintenance.Schedule, evs ...maintenance.Event) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	ok, err := affected(tx.ExecContext(ctx, `UPDATE maintenance_results SET state = ?, verdict = ?, summary = ?, measure_json = ?, error = ?,
		observed_at = ?, finished_at = ? WHERE id = ? AND state = ?`, string(r.State), string(r.Verdict), r.Summary, toJSON(r.Measure), r.Error,
		timeOrNull(r.ObservedAt), timeOrNull(r.FinishedAt), r.ID, string(maintenance.RunPending)))
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, updateSchedule, updateArgs(m)...); err != nil {
		return false, err
	}
	if err := s.appendEvents(ctx, tx, evs); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Results returns a schedule's results, newest first.
func (s *Store) Results(ctx context.Context, scheduleID string, limit int) ([]maintenance.Result, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.results(ctx, `SELECT `+resultCols+` FROM maintenance_results WHERE schedule_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?`,
		scheduleID, limit)
}

// CompactResults deletes finished results beyond each schedule's newest keep.
func (s *Store) CompactResults(ctx context.Context, keep, limit int) (int, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM (
		SELECT id, state, ROW_NUMBER() OVER (PARTITION BY schedule_id ORDER BY created_at DESC, rowid DESC) AS n FROM maintenance_results
	) WHERE n > ? AND state = ? LIMIT ?`, keep, string(maintenance.RunDone), limit+1)
	if err != nil {
		return 0, false, err
	}
	var drop []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, false, err
		}
		drop = append(drop, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	done := len(drop) <= limit
	drop = drop[:min(len(drop), limit)]
	if len(drop) == 0 {
		return 0, done, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?, ", len(drop)), ", ")
	args := make([]any, len(drop))
	for i, id := range drop {
		args[i] = id
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM maintenance_results WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	return int(n), done, err
}

// DeleteProject deletes a project's schedules and results.
func (s *Store) DeleteProject(ctx context.Context, projectID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := tx.ExecContext(ctx, `DELETE FROM maintenance_results WHERE project_id = ?`, projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM maintenance_schedules WHERE project_id = ?`, projectID); err != nil {
		return err
	}
	return tx.Commit()
}
