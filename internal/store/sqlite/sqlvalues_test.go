package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestIsUniqueReadsTheConstraintCode(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	db := st.DB()
	if _, err := db.ExecContext(ctx, `CREATE TABLE kit (id TEXT PRIMARY KEY, name TEXT UNIQUE, n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO kit VALUES ('a', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	_, pk := db.ExecContext(ctx, `INSERT INTO kit VALUES ('a', 'y', 1)`)
	_, uniq := db.ExecContext(ctx, `INSERT INTO kit VALUES ('b', 'x', 1)`)
	_, notNull := db.ExecContext(ctx, `INSERT INTO kit VALUES ('c', 'z', NULL)`)
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"primary key", pk, true},
		{"unique", uniq, true},
		{"wrapped", fmt.Errorf("create: %w", uniq), true},
		{"not null", notNull, false},
		{"other", errors.New("UNIQUE constraint failed: kit.name"), false},
		{"nil", nil, false},
	} {
		if got := IsUnique(c.err); got != c.want {
			t.Errorf("IsUnique(%s: %v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func TestNullTimeRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 500, time.FixedZone("x", 3600))
	if FormatNullTime(nil) != nil || FormatNullTime(&time.Time{}) != nil {
		t.Fatal("a nil or zero time must be NULL")
	}
	s, _ := FormatNullTime(&at).(string)
	got := ParseNullTime(sqlNullString(s))
	if got == nil || !got.Equal(at) || got.Location() != time.UTC {
		t.Fatalf("round trip = %v, want %v in UTC", got, at)
	}
	if ParseNullTime(sqlNullString("")) != nil {
		t.Fatal("an empty column must read as nil")
	}
}

func sqlNullString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
