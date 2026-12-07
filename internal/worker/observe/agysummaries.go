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

// agyRunStatus is a conversation's run status as agy writes it in the status column of
// conversation_summaries.db: the names of its CascadeRunStatus enum (agy 1.5.25). Rows
// an older agy wrote have "".
type agyRunStatus string

const (
	agyRunUnspecified agyRunStatus = "CASCADE_RUN_STATUS_UNSPECIFIED"
	agyRunIdle        agyRunStatus = "CASCADE_RUN_STATUS_IDLE"
	agyRunRunning     agyRunStatus = "CASCADE_RUN_STATUS_RUNNING"
	agyRunCanceling   agyRunStatus = "CASCADE_RUN_STATUS_CANCELING"
	agyRunBusy        agyRunStatus = "CASCADE_RUN_STATUS_BUSY"
)

// chatStatus is the live status a run status shows: idle, or working while a turn runs
// (or is being cancelled); "" when it tells nothing (unspecified, empty, or a value
// this agy doesn't write).
func (r agyRunStatus) chatStatus() protocol.ChatStatus {
	switch r {
	case agyRunIdle:
		return protocol.ChatStatusIdle
	case agyRunRunning, agyRunCanceling, agyRunBusy:
		return protocol.ChatStatusWorking
	case agyRunUnspecified:
	}
	return ""
}

// agySummary is one conversation's row in <dir>/conversation_summaries.db: its generated
// title and its run status.
type agySummary struct {
	title  string
	status agyRunStatus
}

// agySummaries caches the conversation titles and run statuses agy keeps in
// <dir>/conversation_summaries.db. agy writes generated titles and run status changes
// there (a Ctrl-C too, which writes no step to conversations/<id>.db), so they arrive
// without the conversation's own database changing (the registry reports Session.Title
// and Session.Status changes on their own).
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

// readAgySummaries reads every conversation's title and run status in an agy
// conversation_summaries.db. agy declares the columns NOT NULL, but conversation_id is a
// text primary key, which SQLite lets be NULL: a NULL reads as empty.
func readAgySummaries(ctx context.Context, path string) (map[string]agySummary, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qctx, `SELECT COALESCE(conversation_id, ''), COALESCE(title, ''), COALESCE(status, '') FROM conversation_summaries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]agySummary{}
	for rows.Next() {
		var id, title, status string
		if err := rows.Scan(&id, &title, &status); err != nil {
			return nil, err
		}
		sum := agySummary{title: strings.TrimSpace(title), status: agyRunStatus(status)}
		if id != "" && (sum.title != "" || sum.status != "") {
			out[id] = sum
		}
	}
	return out, rows.Err()
}
