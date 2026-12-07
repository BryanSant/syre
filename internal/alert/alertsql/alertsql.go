// Package alertsql is the alert domain's store in the hub's SQLite database
// (internal/alert). Its tables are in their own schema file (schema.sql), registered with
// the base schema; it shares the hub's connection.
package alertsql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/alert"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "alert.sql", SQL: schema, Storage: []sqlite.StorageKind{{
		Kind: "alerts", Label: "Alert sources", RowBytes: 400, Tables: []string{"alert_sources", "alert_firing"},
	}}})
}

// Store implements alert.Store.
type Store struct{ db *sql.DB }

var _ alert.Store = (*Store)(nil)

// New returns the store in db.
func New(db *sql.DB) *Store { return &Store{db: db} }

const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s) //nolint:errcheck // written by formatTime: a zero time means the column was empty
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

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", alert.ErrNotFound, what)
	}
	return err
}

const sourceCols = `id, sid, project_id, environment_id, name, kind, url, username, sealed, interval_ms, routes_json, enabled, last_poll_at,
	last_ok_at, last_error, firing, unmapped, failures, backoff_until, created_by, created_at, updated_at`

func scanSource(row interface{ Scan(...any) error }) (alert.AlertSource, error) {
	var (
		s                     alert.AlertSource
		kind, routes, cr, upd string
		enabled               int
		poll, ok, backoff     sql.NullString
	)
	if err := row.Scan(&s.ID, &s.SID, &s.ProjectID, &s.EnvironmentID, &s.Name, &kind, &s.URL, &s.Username, &s.Sealed, &s.IntervalMS, &routes,
		&enabled, &poll, &ok, &s.LastError, &s.Firing, &s.Unmapped, &s.Failures, &backoff, &s.CreatedBy, &cr, &upd); err != nil {
		return s, notFound(err, "alert source")
	}
	s.Kind, s.Enabled, s.HasSecret = alert.SourceKind(kind), enabled != 0, s.Sealed != ""
	if err := json.Unmarshal([]byte(routes), &s.Routes); err != nil {
		return s, fmt.Errorf("alert source %s: routes: %w", s.SID, err)
	}
	s.LastPollAt, s.LastOKAt, s.BackoffUntil, s.CreatedAt, s.UpdatedAt = nullTime(poll), nullTime(ok), nullTime(backoff), parseTime(cr), parseTime(upd)
	return s, nil
}

func routesJSON(rs []alert.Route) (string, error) {
	if rs == nil {
		rs = []alert.Route{}
	}
	b, err := json.Marshal(rs)
	return string(b), err
}

// CreateSource inserts a source, minting its id and sid.
func (s *Store) CreateSource(ctx context.Context, src alert.AlertSource) (alert.AlertSource, error) {
	src.ID = ids.UUID()
	sid, err := ids.New(ids.AlertSource, func(sid string) (bool, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM alert_sources WHERE sid = ?`, sid).Scan(&n)
		return n > 0, err
	})
	if err != nil {
		return src, err
	}
	src.SID = sid
	routes, err := routesJSON(src.Routes)
	if err != nil {
		return src, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO alert_sources (`+sourceCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		src.ID, src.SID, src.ProjectID, src.EnvironmentID, src.Name, string(src.Kind), src.URL, src.Username, src.Sealed, src.IntervalMS, routes,
		boolInt(src.Enabled), timeOrNull(src.LastPollAt), timeOrNull(src.LastOKAt), src.LastError, src.Firing, src.Unmapped, src.Failures,
		timeOrNull(src.BackoffUntil), src.CreatedBy, formatTime(src.CreatedAt), formatTime(src.UpdatedAt))
	return src, err
}

func (s *Store) GetSource(ctx context.Context, id string) (alert.AlertSource, error) {
	return scanSource(s.db.QueryRowContext(ctx, `SELECT `+sourceCols+` FROM alert_sources WHERE id = ?`, id))
}

func (s *Store) ResolveSource(ctx context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("%w: no alert source named", alert.ErrNotFound)
	}
	ref = ids.Normalize(ref)
	col := "id"
	if kind, _, ok := ids.Parse(ref); ok {
		if kind != ids.AlertSource {
			return "", fmt.Errorf("%w: alert source %s", alert.ErrNotFound, ref)
		}
		col = "sid"
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM alert_sources WHERE `+col+` = ?`, ref).Scan(&id)
	return id, notFound(err, "alert source "+ref)
}

func (s *Store) ListSources(ctx context.Context, f alert.Filter) ([]alert.AlertSource, error) {
	var where []string
	var args []any
	if f.ProjectID != "" {
		where, args = append(where, "project_id = ?"), append(args, f.ProjectID)
	}
	if f.Enabled {
		where = append(where, "enabled = 1")
	}
	q := `SELECT ` + sourceCols + ` FROM alert_sources`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []alert.AlertSource
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSource(ctx context.Context, src alert.AlertSource) error {
	routes, err := routesJSON(src.Routes)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE alert_sources SET environment_id = ?, name = ?, kind = ?, url = ?, username = ?, sealed = ?,
		interval_ms = ?, routes_json = ?, enabled = ?, last_poll_at = ?, last_ok_at = ?, last_error = ?, firing = ?, unmapped = ?, failures = ?,
		backoff_until = ?, updated_at = ? WHERE id = ?`,
		src.EnvironmentID, src.Name, string(src.Kind), src.URL, src.Username, src.Sealed, src.IntervalMS, routes, boolInt(src.Enabled),
		timeOrNull(src.LastPollAt), timeOrNull(src.LastOKAt), src.LastError, src.Firing, src.Unmapped, src.Failures, timeOrNull(src.BackoffUntil),
		formatTime(src.UpdatedAt), src.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: alert source %s", alert.ErrNotFound, src.ID)
	}
	return nil
}

func (s *Store) DeleteSource(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM alert_sources WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: alert source %s", alert.ErrNotFound, id)
	}
	return nil
}

func (s *Store) Firing(ctx context.Context, sourceID string) ([]alert.Firing, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source_id, key, environment_id, service, labels_json, detail, incident_id, since, last_seen
		FROM alert_firing WHERE source_id = ? ORDER BY since, key`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []alert.Firing
	for rows.Next() {
		var f alert.Firing
		var labels, since, seen string
		if err := rows.Scan(&f.SourceID, &f.Key, &f.EnvironmentID, &f.Service, &labels, &f.Detail, &f.IncidentID, &since, &seen); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &f.Labels); err != nil {
			return nil, fmt.Errorf("firing alert %s: labels: %w", f.Key, err)
		}
		f.Since, f.LastSeen = parseTime(since), parseTime(seen)
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) PutFiring(ctx context.Context, f alert.Firing) error {
	labels, err := json.Marshal(f.Labels, json.Deterministic(true))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO alert_firing (source_id, key, environment_id, service, labels_json, detail, incident_id, since, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (source_id, key) DO UPDATE SET environment_id = excluded.environment_id, service = excluded.service,
		labels_json = excluded.labels_json, detail = excluded.detail, incident_id = excluded.incident_id, last_seen = excluded.last_seen`,
		f.SourceID, f.Key, f.EnvironmentID, f.Service, string(labels), f.Detail, f.IncidentID, formatTime(f.Since), formatTime(f.LastSeen))
	return err
}

func (s *Store) DeleteFiring(ctx context.Context, sourceID, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM alert_firing WHERE source_id = ? AND key = ?`, sourceID, key)
	return err
}
