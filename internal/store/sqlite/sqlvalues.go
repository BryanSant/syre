package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	sqlite3 "modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

// The helpers below are how every store on the hub's database (this one and the
// domains' *sql packages) writes and reads its columns, so all timestamps share one
// layout and sort the same way as text.

// TimeLayout is a fixed-width UTC timestamp layout. Unlike time.RFC3339Nano it never
// strips trailing fractional zeros, so stored values sort correctly as text
// (RFC3339Nano would order "...05.5Z" before "...05Z" because '.' < 'Z'). Every write
// goes through FormatTime.
const TimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// FormatTime renders t for a timestamp column.
func FormatTime(t time.Time) string { return t.UTC().Format(TimeLayout) }

// ParseTime parses a timestamp written by FormatTime; anything else (an empty column)
// is the zero time.
func ParseTime(s string) time.Time {
	t, _ := time.Parse(TimeLayout, s) //nolint:errcheck // written by FormatTime: a zero time means the column was empty
	return t
}

// FormatNullTime is the value for a nullable timestamp column: NULL for a nil or zero
// t, else FormatTime(*t).
func FormatNullTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return FormatTime(*t)
}

// ParseNullTime reads a nullable timestamp column: nil for NULL or empty.
func ParseNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := ParseTime(v.String)
	return &t
}

// BoolInt is the value for a 0/1 boolean column.
func BoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// IsUnique reports whether err is a UNIQUE (or PRIMARY KEY) constraint failure.
func IsUnique(err error) bool {
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	return se.Code() == sqlitelib.SQLITE_CONSTRAINT_UNIQUE || se.Code() == sqlitelib.SQLITE_CONSTRAINT_PRIMARYKEY
}

// Affected reports whether a statement's result changed a row.
func Affected(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Rollback abandons tx: deferred by every transaction, it does nothing once Commit ran
// (the error it then returns, sql.ErrTxDone, says only that).
func Rollback(tx *sql.Tx) {
	_ = tx.Rollback() // nothing to report: committed already, or the change is abandoned
}

// NotFound turns sql.ErrNoRows into notFound (a store's own ErrNotFound) naming what;
// any other err is returned as it is.
func NotFound(err, notFound error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", notFound, what)
	}
	return err
}
