package observe

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"time"
)

// agySummaries caches the conversation titles agy keeps in <dir>/conversation_summaries.db.
// agy generates a conversation's title some time after its first prompt and writes it
// there, not in conversations/<id>.db, so a title arrives without the conversation's own
// database changing (the registry reports a Session.Title change on its own).
type agySummaries struct {
	path string

	// mu serializes snapshots: discovery runs from more than one goroutine (the
	// registry's loop, and Poll), and one read of a changed database serves them all.
	mu     sync.Mutex
	mod    time.Time
	size   int64
	titles map[string]string // conversation id → title; replaced, never changed in place
}

// snapshot returns the titles, reading the database again only when it (or its WAL)
// changed since the last good read. A read that fails keeps the last titles and is tried
// again on the next call.
func (s *agySummaries) snapshot(ctx context.Context) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	mod, size, err := sqliteStamp(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		// agy creates it with the first title: none yet (or it was deleted).
		s.mod, s.size, s.titles = time.Time{}, 0, nil
		return nil
	}
	if err != nil || s.titles != nil && s.mod.Equal(mod) && s.size == size {
		return s.titles
	}
	titles, err := readAgySummaries(ctx, s.path)
	if err != nil {
		return s.titles
	}
	s.mod, s.size, s.titles = mod, size, titles
	return titles
}

// readAgySummaries reads every non-empty title in an agy conversation_summaries.db.
func readAgySummaries(ctx context.Context, path string) (map[string]string, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qctx, `SELECT conversation_id, title FROM conversation_summaries WHERE title != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			return nil, err
		}
		if title = strings.TrimSpace(title); id != "" && title != "" {
			out[id] = title
		}
	}
	return out, rows.Err()
}
