package observe

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// agySummary is the per-conversation metadata agy stores in <dir>/conversation_summaries.db.
type agySummary struct {
	title  string
	status protocol.ChatStatus
}

// agySummaries caches the conversation titles and live run statuses agy keeps in
// <dir>/conversation_summaries.db. agy writes generated titles and run status changes
// (including Ctrl-C cancellations that do not append a cancelled step to
// conversations/<id>.db) there, so updates arrive without the conversation's own
// database changing (the registry reports Session.Title and Session.Status changes on
// their own).
type agySummaries struct {
	path string

	// mu serializes snapshots: discovery runs from more than one goroutine (the
	// registry's loop, and Poll), and one read of a changed database serves them all.
	mu   sync.Mutex
	mod  time.Time
	size int64
	sums map[string]agySummary // conversation id → summary; replaced, never changed in place
}

// snapshot returns the summaries, reading the database again only when it (or its WAL)
// changed since the last good read. A read that fails keeps the last summaries and is
// tried again on the next call.
func (s *agySummaries) snapshot(ctx context.Context) map[string]agySummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	mod, size, err := sqliteStamp(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		// agy creates it with the first conversation: none yet (or it was deleted).
		s.mod, s.size, s.sums = time.Time{}, 0, nil
		return nil
	}
	if err != nil || s.sums != nil && s.mod.Equal(mod) && s.size == size {
		return s.sums
	}
	sums, err := readAgySummaries(ctx, s.path)
	if err != nil {
		return s.sums
	}
	s.mod, s.size, s.sums = mod, size, sums
	return sums
}

// agySummaryStatus maps agy's conversation_summaries (status, not_fully_idle) columns
// to a live ChatStatus, or "" when unknown.
func agySummaryStatus(status string, notFullyIdle int) protocol.ChatStatus {
	if status == "CASCADE_RUN_STATUS_RUNNING" || notFullyIdle != 0 {
		return protocol.ChatStatusWorking
	}
	if status == "CASCADE_RUN_STATUS_IDLE" {
		return protocol.ChatStatusIdle
	}
	return ""
}

// readAgySummaries reads every conversation's title and run status in an agy
// conversation_summaries.db.
func readAgySummaries(ctx context.Context, path string) (map[string]agySummary, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qctx, `SELECT conversation_id, title, status, not_fully_idle FROM conversation_summaries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]agySummary{}
	for rows.Next() {
		var id, title, status string
		var notFullyIdle int
		if err := rows.Scan(&id, &title, &status, &notFullyIdle); err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		sum := agySummary{
			title:  strings.TrimSpace(title),
			status: agySummaryStatus(status, notFullyIdle),
		}
		if sum.title != "" || sum.status != "" {
			out[id] = sum
		}
	}
	return out, rows.Err()
}
