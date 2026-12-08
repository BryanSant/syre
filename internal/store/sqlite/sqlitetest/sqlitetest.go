// Package sqlitetest opens hub stores for tests without building the schema each time.
//
// Applying the schema to a new database is most of what a test hub costs: hundreds of
// CREATE statements, which under -race (with checkptr on modernc's C-to-Go code) take
// about a second of CPU and hold modernc libc's process-wide allocator lock while they
// run, so parallel tests queue behind each other's setup. Open builds the schema once
// per process, in a template file made by sqlite.Open itself, and gives each new
// database a copy of it; sqlite.Open then checks that copy's schema as it would any
// existing database's.
package sqlitetest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/BryanSant/syre/internal/store/sqlite"
)

var (
	templateOnce sync.Once
	templateDB   []byte
	templateErr  error
)

// template is the bytes of a new database that sqlite.Open made (schema and default
// project), built on first use.
func template(ctx context.Context) ([]byte, error) {
	templateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "syre-sqlitetest-")
		if err != nil {
			templateErr = err
			return
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "template.db")
		st, err := sqlite.Open(ctx, path)
		if err != nil {
			templateErr = err
			return
		}
		// Closing the last connection checkpoints the WAL into the file and removes it.
		if err := st.Close(); err != nil {
			templateErr = fmt.Errorf("close template database: %w", err)
			return
		}
		templateDB, templateErr = os.ReadFile(path)
	})
	return templateDB, templateErr
}

// Open is sqlite.Open for tests: a database file that does not exist yet starts as a
// copy of the template, and anything else (an existing file, as a restarted hub opens,
// or a special name such as ":memory:") goes to sqlite.Open as given.
func Open(ctx context.Context, path string) (*sqlite.SQLiteStore, error) {
	if path == "" || strings.HasPrefix(path, ":") || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return sqlite.Open(ctx, path)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return sqlite.Open(ctx, path)
	}
	raw, err := template(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlitetest template: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return sqlite.Open(ctx, path)
}
