package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
)

// Snapshot writes a consistent copy of the database at path to dst, which must not exist:
// VACUUM INTO reads one transaction's view of the database, so a hub may go on writing
// (WAL) while `syre backup` runs. A database this build did not make is refused
// (ErrIncompatibleSchema): back it up with the build that runs it.
func Snapshot(ctx context.Context, path, dst string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("the database %s: %w", path, err)
	}
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%s exists already", dst)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Not query_only: SQLite counts VACUUM INTO as a write, though the database is only
	// read.
	db, err := openRaw(ctx, path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := checkSchema(ctx, db, schemaFiles()); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return fmt.Errorf("snapshot %s: %w", path, err)
	}
	return nil
}

// OpenReadOnly opens the database at path for reading only, applying no schema: for
// reading a snapshot's tables (a backup's hosted repos) or taking one.
func OpenReadOnly(ctx context.Context, path string) (*sql.DB, error) { return openRaw(ctx, path, true) }

// openRaw opens the database at path without applying the schema.
func openRaw(ctx context.Context, path string, queryOnly bool) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	if queryOnly {
		q.Add("_pragma", "query_only(1)")
	}
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close() // it never opened
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	return db, nil
}
