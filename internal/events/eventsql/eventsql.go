// Package eventsql is the event bus's outbox in the hub's SQLite database
// (internal/events). Its table is in its own schema file (schema.sql), registered with
// the base schema so every hub database has it.
package eventsql

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/BryanSant/syre/internal/events"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

//go:embed schema.sql
var schema string

func init() {
	sqlite.RegisterSchema(sqlite.Schema{File: "events.sql", SQL: schema})
}

// timeLayout sorts as text (fixed width, UTC), like the base schema's timestamps.
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeLayout, s)
	return t
}

// Outbox implements events.Store on the hub's database.
type Outbox struct {
	db *sql.DB
}

// New returns the outbox in db (its schema applied).
func New(db *sql.DB) *Outbox { return &Outbox{db: db} }

var _ events.Store = (*Outbox)(nil)

// Append records drafts in a transaction of its own.
func (o *Outbox) Append(ctx context.Context, drafts ...events.Draft) error {
	if len(drafts) == 0 {
		return nil
	}
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := appendDrafts(ctx, tx, drafts); err != nil {
		return err
	}
	return tx.Commit()
}

// AppendTx records evs in tx, the transaction of the change they describe: they exist
// if and only if it commits. The caller kicks the bus after the commit.
func (o *Outbox) AppendTx(ctx context.Context, tx *sql.Tx, evs ...events.Event) error {
	drafts := make([]events.Draft, 0, len(evs))
	for _, ev := range evs {
		d, err := events.Encode(ev)
		if err != nil {
			return err
		}
		drafts = append(drafts, d)
	}
	return appendDrafts(ctx, tx, drafts)
}

func appendDrafts(ctx context.Context, tx *sql.Tx, drafts []events.Draft) error {
	now := formatTime(time.Now())
	for _, d := range drafts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO event_outbox (type, payload, created_at, next_at) VALUES (?, ?, ?, ?)`,
			d.Type, string(d.Payload), now, now); err != nil {
			return err
		}
	}
	return nil
}

// Due returns undelivered events due at now, oldest first.
func (o *Outbox) Due(ctx context.Context, now time.Time, limit int) ([]events.Record, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT id, type, payload, created_at, attempts, handled_json FROM event_outbox
		WHERE delivered_at IS NULL AND next_at <= ? ORDER BY id LIMIT ?`, formatTime(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []events.Record
	for rows.Next() {
		var (
			r                         events.Record
			payload, created, handled string
		)
		if err := rows.Scan(&r.ID, &r.Type, &payload, &created, &r.Attempts, &handled); err != nil {
			return nil, err
		}
		r.Payload, r.CreatedAt = []byte(payload), parseTime(created)
		if err := json.Unmarshal([]byte(handled), &r.Handled); err != nil {
			// Read as "handled by none", it would be delivered again to every subscriber.
			return nil, fmt.Errorf("event %d: read its handled subscribers: %w", r.ID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Handled records that subscriber handled event id.
func (o *Outbox) Handled(ctx context.Context, id int64, subscriber string) error {
	_, err := o.db.ExecContext(ctx, `UPDATE event_outbox SET handled_json = json_insert(handled_json, '$[#]', ?) WHERE id = ?`, subscriber, id)
	return err
}

// Retry records a failed attempt.
func (o *Outbox) Retry(ctx context.Context, id int64, attempts int, next time.Time, why string) error {
	if len(why) > 2000 {
		why = why[:2000]
	}
	_, err := o.db.ExecContext(ctx, `UPDATE event_outbox SET attempts = ?, next_at = ?, last_error = ? WHERE id = ?`,
		attempts, formatTime(next), why, id)
	return err
}

// Delivered marks event id delivered (or given up on, with dead).
func (o *Outbox) Delivered(ctx context.Context, id int64, at time.Time, dead bool) error {
	d := 0
	if dead {
		d = 1
	}
	_, err := o.db.ExecContext(ctx, `UPDATE event_outbox SET delivered_at = ?, dead = ? WHERE id = ?`, formatTime(at), d, id)
	return err
}

// Prune deletes delivered events older than delivered, and dead ones older than dead.
func (o *Outbox) Prune(ctx context.Context, delivered, dead time.Time) (int64, error) {
	res, err := o.db.ExecContext(ctx, `DELETE FROM event_outbox WHERE delivered_at IS NOT NULL
		AND ((dead = 0 AND delivered_at < ?) OR (dead = 1 AND delivered_at < ?))`, formatTime(delivered), formatTime(dead))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
