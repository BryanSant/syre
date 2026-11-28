package observe

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // agents' own session stores (cursor-agent, agy) are SQLite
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
