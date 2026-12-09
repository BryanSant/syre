package observe

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // agents' own session stores (grok 2.0, agy) are SQLite
)

// openReadOnlySQLite opens another program's SQLite database for one short read,
// never writing to it (query_only) and waiting briefly on its locks.
//
// While the program has a WAL database open, its -wal and -shm files exist and a
// read-only connection reads alongside its writer. Once it closes the database they are
// gone, and a read-only connection can't create the -shm it needs ("unable to open
// database file"); then nothing is writing, so the file is opened immutable (no locks,
// no -shm). Should the program reopen it mid-read, the read may see a torn page: the
// caller decodes defensively and reads again on the next poll.
func openReadOnlySQLite(path string) (*sql.DB, error) {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/Users/... → file:///C:/Users/...
	}
	q := "?mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(1)"
	if _, err := os.Stat(path + "-wal"); err != nil {
		q = "?mode=ro&immutable=1&_pragma=query_only(1)"
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: p}).String()+q)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// sqliteStamp is what tells that a SQLite database changed: its file's mtime and size,
// counting its WAL when the WAL holds writes (an empty one can be a reader's leftover).
func sqliteStamp(path string) (mod time.Time, size int64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, 0, err
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, 0, fmt.Errorf("%s is not a regular file", path)
	}
	mod, size = info.ModTime(), info.Size()
	if w, err := os.Stat(path + "-wal"); err == nil && w.Size() > 0 {
		size += w.Size()
		if w.ModTime().After(mod) {
			mod = w.ModTime()
		}
	}
	return mod, size, nil
}

// RefreshStamp updates s.ModTime and s.Size from disk, counting the SQLite WAL for
// WAL-backed stores so callers reading a remembered Session see writes made since the
// last discovery.
func RefreshStamp(s *Session) error {
	switch s.Store {
	case StoreAgy, StoreOpencode, StoreGrokHost:
		mod, size, err := sqliteStamp(s.Path)
		if err != nil {
			return err
		}
		s.ModTime, s.Size = mod, size
		return nil
	case StoreClaude, StoreCodex, StoreGrokUpdates, StoreCopilot, StoreMuse, StorePi, StoreKiro:
	default:
	}
	info, err := os.Stat(s.Path)
	if err != nil {
		return err
	}
	s.ModTime, s.Size = info.ModTime(), info.Size()
	return nil
}
