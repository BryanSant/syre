package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrIncompatibleSchema means the database was created by a different Syre build, from
// another version of the schema. Syre never upgrades a database: the user deletes the
// Syre home and sets up again.
var ErrIncompatibleSchema = errors.New("this database was made by a different Syre build; " +
	"delete your Syre home (~/.syre, or the directory --home / $SYRE_HOME names) and re-run `syre setup`")

// schemaFile is the only schema file. Schema changes edit it in place.
const schemaFile = "001_schema.sql"

//go:embed migrations/001_schema.sql
var schemaSQL string

// SchemaChecksum is the hex SHA-256 of the schema this build creates and accepts. Two
// builds can share a database only when their checksums are equal.
func SchemaChecksum() string {
	sum := sha256.Sum256([]byte(schemaSQL))
	return hex.EncodeToString(sum[:])
}

// applySchema creates the schema in an empty database and records its checksum. Any other
// database must record exactly this schema file with this checksum; otherwise it is
// refused with ErrIncompatibleSchema and left untouched.
func applySchema(ctx context.Context, db *sql.DB) error {
	var objects int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master`).Scan(&objects); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if objects > 0 {
		return checkSchema(ctx, db)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			name TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL,
			checksum TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		return fmt.Errorf("apply %s: %w", schemaFile, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (name, applied_at, checksum) VALUES (?, ?, ?)`,
		schemaFile, formatTime(time.Now()), SchemaChecksum(),
	); err != nil {
		return fmt.Errorf("record %s: %w", schemaFile, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s: %w", schemaFile, err)
	}
	return nil
}

// checkSchema refuses a non-empty database unless schema_migrations records exactly
// schemaFile with the checksum of the schema this build ships.
func checkSchema(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT name, checksum FROM schema_migrations`)
	if err != nil {
		// No schema_migrations table (or not this shape): not a database this build made.
		return ErrIncompatibleSchema
	}
	defer rows.Close()
	want := SchemaChecksum()
	n := 0
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		n++
		if name != schemaFile || sum != want {
			return ErrIncompatibleSchema
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	if n != 1 {
		return ErrIncompatibleSchema
	}
	return nil
}
