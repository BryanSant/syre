package sqlite

import (
	"context"
	"database/sql"
	"sync"
)

// stmtCacheMax bounds the cache: queries built at run time (a variable number of
// placeholders) beyond it run unprepared instead of growing it.
const stmtCacheMax = 512

// stmtCache keeps each statement the store runs outside a transaction prepared on its
// one connection. Compiling a statement is most of what a simple read or write costs in
// SQLite (parsing, name resolution and planning against a schema of hundreds of
// tables), and the hub runs the same few hundred over and over: on every heartbeat,
// scheduler pass and fleet update. A script of several statements prepares too (the
// driver runs it statement by statement each time).
type stmtCache struct {
	db *sql.DB

	mu    sync.Mutex
	stmts map[string]*sql.Stmt
}

// stmt returns query prepared, or nil when it cannot be (the cache is full, or the
// query does not prepare: the caller runs it unprepared and gets its error).
func (c *stmtCache) stmt(ctx context.Context, query string) *sql.Stmt {
	c.mu.Lock()
	st, ok := c.stmts[query]
	full := len(c.stmts) >= stmtCacheMax
	c.mu.Unlock()
	if ok {
		return st
	}
	if full {
		return nil
	}
	// Prepared without the lock: preparing waits for the connection, which a
	// transaction may hold.
	st, err := c.db.PrepareContext(ctx, query)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.stmts[query]; ok {
		_ = st.Close()
		return cur
	}
	if c.stmts == nil {
		c.stmts = map[string]*sql.Stmt{}
	}
	c.stmts[query] = st
	return st
}

// close closes every prepared statement.
func (c *stmtCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, st := range c.stmts {
		_ = st.Close()
	}
	c.stmts = nil
}

// query is s.db.QueryContext through the statement cache.
func (s *SQLiteStore) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if st := s.stmts.stmt(ctx, query); st != nil {
		return st.QueryContext(ctx, args...)
	}
	return s.db.QueryContext(ctx, query, args...)
}

// exec is s.db.ExecContext through the statement cache.
func (s *SQLiteStore) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if st := s.stmts.stmt(ctx, query); st != nil {
		return st.ExecContext(ctx, args...)
	}
	return s.db.ExecContext(ctx, query, args...)
}

// queryRow is s.db.QueryRowContext through the statement cache.
func (s *SQLiteStore) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if st := s.stmts.stmt(ctx, query); st != nil {
		return st.QueryRowContext(ctx, args...)
	}
	return s.db.QueryRowContext(ctx, query, args...)
}
