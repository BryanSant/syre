package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrIncompatibleSchema means the database was created by a different Syre build, from
// another version of the schema. Syre never upgrades a database: the user deletes the
// Syre home and sets up again.
var ErrIncompatibleSchema = errors.New("this database was made by a different Syre build; " +
	"delete your Syre home (~/.syre, or the directory --home / $SYRE_HOME names) and re-run `syre setup`")

// schemaFile is the base schema file. Schema changes edit it in place.
const schemaFile = "001_schema.sql"

//go:embed migrations/001_schema.sql
var schemaSQL string

// Schema is a factory domain's own schema file (docs/design/modules.md, "Stores and
// schema files"): its tables, applied beside the base schema in a new database and
// checked by checksum like it. A domain's SQLite store registers it from an init func
// (RegisterSchema), so every build that links the domain creates and accepts its
// tables. Like the base schema it is edited in place; there are no upgrade files.
type Schema struct {
	// File names it in schema_migrations ("pipeline.sql").
	File string
	SQL  string
	// Storage puts its tables in the Settings → Storage breakdown.
	Storage []StorageKind
}

// StorageKind is one line of the storage breakdown a domain's tables make up.
type StorageKind struct {
	Kind, Label string
	// RowBytes is the typical row size the estimate falls back to (indexes included).
	RowBytes int64
	Tables   []string
}

var (
	schemasMu sync.Mutex
	schemas   []Schema // sorted by File
)

// RegisterSchema adds a domain's schema file to every database Open creates or
// accepts. Call it from an init func; it panics on a duplicate file.
func RegisterSchema(s Schema) {
	schemasMu.Lock()
	defer schemasMu.Unlock()
	if s.File == schemaFile || slices.ContainsFunc(schemas, func(o Schema) bool { return o.File == s.File }) {
		panic("sqlite: schema file " + s.File + " is registered twice")
	}
	schemas = append(schemas, s)
	slices.SortFunc(schemas, func(a, b Schema) int { return strings.Compare(a.File, b.File) })
}

// schemaFiles is the base schema followed by every registered domain schema.
func schemaFiles() []Schema {
	schemasMu.Lock()
	defer schemasMu.Unlock()
	return append([]Schema{{File: schemaFile, SQL: schemaSQL}}, schemas...)
}

func checksumOf(sqlText string) string {
	sum := sha256.Sum256([]byte(sqlText))
	return hex.EncodeToString(sum[:])
}

// SchemaChecksum is the hex SHA-256 of the schema this build creates and accepts: the
// base schema and every registered domain schema. Two builds can share a database only
// when their checksums are equal.
func SchemaChecksum() string {
	h := sha256.New()
	for _, f := range schemaFiles() {
		fmt.Fprintf(h, "%s %s\n", f.File, checksumOf(f.SQL))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// applySchema creates the schema (the base file and every registered domain file) in
// an empty database and records each file's checksum. Any other database must record
// exactly these files with these checksums; otherwise it is refused with
// ErrIncompatibleSchema and left untouched.
func applySchema(ctx context.Context, db *sql.DB) error {
	var objects int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master`).Scan(&objects); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	files := schemaFiles()
	if objects > 0 {
		return checkSchema(ctx, db, files)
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
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, f.SQL); err != nil {
			return fmt.Errorf("apply %s: %w", f.File, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (name, applied_at, checksum) VALUES (?, ?, ?)`,
			f.File, formatTime(time.Now()), checksumOf(f.SQL),
		); err != nil {
			return fmt.Errorf("record %s: %w", f.File, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema: %w", err)
	}
	return nil
}

// checkSchema refuses a non-empty database unless schema_migrations records exactly
// files with the checksums of the schema this build ships.
func checkSchema(ctx context.Context, db *sql.DB, files []Schema) error {
	rows, err := db.QueryContext(ctx, `SELECT name, checksum FROM schema_migrations`)
	if err != nil {
		// No schema_migrations table (or not this shape): not a database this build made.
		return ErrIncompatibleSchema
	}
	defer rows.Close()
	want := make(map[string]string, len(files))
	for _, f := range files {
		want[f.File] = checksumOf(f.SQL)
	}
	n := 0
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		n++
		if w, ok := want[name]; !ok || sum != w {
			return ErrIncompatibleSchema
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	if n != len(files) {
		return ErrIncompatibleSchema
	}
	return nil
}
