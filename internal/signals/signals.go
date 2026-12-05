// Package signals implements Syre's ephemeral agent-coordination sub-channel
// backed by an isolated SQLite database (signals.db) and an in-memory hub notifier
// (docs/design/work.md#ephemeral-agent-coordination-sub-channel-signalsdb).
package signals

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// RecipientBroadcast addresses every agent collaborating on a scope.
	RecipientBroadcast = "*"

	// MaxBodyBytes is the soft payload cap for a single ephemeral signal.
	MaxBodyBytes = 4096

	// DefaultTTL is the sliding retention window for broadcast/unacked signals.
	DefaultTTL = 24 * time.Hour

	// MaxTTL bounds caller-supplied signal TTLs.
	MaxTTL = 72 * time.Hour

	// DefaultAckGrace keeps acked directed signals briefly for debugging before reaping.
	DefaultAckGrace = 10 * time.Minute

	// DefaultCloseGrace keeps signals briefly after an issue/epic closes before reaping.
	DefaultCloseGrace = time.Hour

	// DefaultReapInterval is how often the background reaper deletes expired/acked rows.
	DefaultReapInterval = 5 * time.Minute
)

// Signal kinds.
const (
	KindHandoff    = "handoff"
	KindFileClaim  = "file_claim"
	KindReviewNote = "review_note"
	KindStatus     = "status"
	KindPing       = "ping"
	KindNudge      = "nudge"
	KindArtifact   = "artifact"
)

// ValidKinds lists the supported signal kinds.
var ValidKinds = []string{
	KindHandoff,
	KindFileClaim,
	KindReviewNote,
	KindStatus,
	KindPing,
	KindNudge,
	KindArtifact,
}

// ErrNotFound is returned when a signal seq does not exist.
var ErrNotFound = errors.New("signal not found")

// ErrInvalid is returned when signal arguments fail validation.
var ErrInvalid = errors.New("invalid signal")

// Signal is one ephemeral coordination message attached to an issue or epic scope.
type Signal struct {
	Seq       int64      `json:"seq"`
	ScopeID   string     `json:"scope_id"`
	Sender    string     `json:"sender"`
	Recipient string     `json:"recipient"`
	Kind      string     `json:"kind"`
	Body      string     `json:"body"`
	AckedAt   *time.Time `json:"acked_at,omitzero"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
}

// SendIn configures a new signal.
type SendIn struct {
	ScopeID   string
	Sender    string
	Recipient string // empty or "*" means broadcast
	Kind      string // defaults to "status"
	Body      string
	TTL       time.Duration
}

// ReadIn configures a cursor-based signal read.
type ReadIn struct {
	ScopeID  string
	Actor    string        // reader actor (sees broadcasts, signals addressed to Actor, and own signals)
	SinceSeq int64         // return signals with seq > SinceSeq
	Limit    int           // default 50, max 200
	Ack      bool          // mark directed signals addressed to Actor as acked
	Wait     time.Duration // optional long-poll duration when no signals are immediately available
}

// Store owns the isolated signals.db SQLite database and in-memory scope notifier.
type Store struct {
	writer *sql.DB
	reader *sql.DB
	path   string

	mu       sync.Mutex
	subs     map[string]map[chan struct{}]struct{}
	onSignal func(scopeID string, sig Signal)
	closed   bool
}

var signalPragmas = []string{
	"auto_vacuum(2)",
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(OFF)",
	"temp_store(MEMORY)",
}

func buildDSN(path string) string {
	q := url.Values{}
	for _, p := range signalPragmas {
		q.Add("_pragma", p)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + q.Encode()
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS signals (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	scope_id   TEXT NOT NULL,
	sender     TEXT NOT NULL,
	recipient  TEXT NOT NULL,
	kind       TEXT NOT NULL,
	body       TEXT NOT NULL,
	acked_at   INTEGER,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_signals_scope_seq ON signals(scope_id, seq);
CREATE INDEX IF NOT EXISTS idx_signals_expires   ON signals(expires_at);
`

// Open opens (or creates) an isolated signals.db at path (or ":memory:" for tests).
// Because signals are deliberately ephemeral and opened with synchronous=OFF, if a
// file-backed database is corrupted after a hard crash, Open removes and recreates it.
func Open(ctx context.Context, path string) (*Store, error) {
	isMemory := path == "" || path == ":memory:" || strings.HasPrefix(path, "file::memory:")
	if path == "" {
		path = ":memory:"
	}
	st, err := openOnce(ctx, path, isMemory)
	if err != nil && !isMemory {
		// Ephemeral contract: drop corrupted signals.db and recreate cleanly.
		_ = os.Remove(path)
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		st, err = openOnce(ctx, path, false)
	}
	return st, err
}

func openOnce(ctx context.Context, path string, isMemory bool) (*Store, error) {
	dsn := buildDSN(path)
	wdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open signals writer %s: %w", path, err)
	}
	wdb.SetMaxOpenConns(1)
	wdb.SetMaxIdleConns(1)
	if err := wdb.PingContext(ctx); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("ping signals writer %s: %w", path, err)
	}
	if _, err := wdb.ExecContext(ctx, schemaSQL); err != nil {
		_ = wdb.Close()
		return nil, fmt.Errorf("init signals schema %s: %w", path, err)
	}

	rdb := wdb
	if !isMemory {
		rdb, err = sql.Open("sqlite", dsn)
		if err != nil {
			_ = wdb.Close()
			return nil, fmt.Errorf("open signals reader %s: %w", path, err)
		}
		rdb.SetMaxOpenConns(4)
		rdb.SetMaxIdleConns(4)
		if err := rdb.PingContext(ctx); err != nil {
			_ = rdb.Close()
			_ = wdb.Close()
			return nil, fmt.Errorf("ping signals reader %s: %w", path, err)
		}
	}

	return &Store{
		writer: wdb,
		reader: rdb,
		path:   path,
		subs:   make(map[string]map[chan struct{}]struct{}),
	}, nil
}

// SetOnSignal registers an optional callback invoked asynchronously after every Send.
func (s *Store) SetOnSignal(fn func(scopeID string, sig Signal)) {
	s.mu.Lock()
	s.onSignal = fn
	s.mu.Unlock()
}

// Close closes the underlying SQLite connections and wakes any waiting readers.
func (s *Store) Close() error {
	s.mu.Lock()
	s.closed = true
	for scope, set := range s.subs {
		for ch := range set {
			close(ch)
		}
		delete(s.subs, scope)
	}
	s.mu.Unlock()

	var err error
	if s.reader != nil && s.reader != s.writer {
		err = s.reader.Close()
	}
	if s.writer != nil {
		if wErr := s.writer.Close(); wErr != nil && err == nil {
			err = wErr
		}
	}
	return err
}

// Send inserts an ephemeral signal and wakes any long-polling readers on scope_id.
func (s *Store) Send(ctx context.Context, in SendIn) (Signal, error) {
	scopeID := strings.TrimSpace(in.ScopeID)
	sender := strings.TrimSpace(in.Sender)
	recipient := strings.TrimSpace(in.Recipient)
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	body := strings.TrimSpace(in.Body)

	if scopeID == "" {
		return Signal{}, fmt.Errorf("%w: scope is required", ErrInvalid)
	}
	if sender == "" {
		sender = "agent/unknown"
	}
	if recipient == "" {
		recipient = RecipientBroadcast
	}
	if kind == "" {
		kind = KindStatus
	}
	if !slices.Contains(ValidKinds, kind) {
		return Signal{}, fmt.Errorf("%w: unknown signal kind %q (valid: %s)", ErrInvalid, kind, strings.Join(ValidKinds, ", "))
	}
	if body == "" {
		return Signal{}, fmt.Errorf("%w: body is required", ErrInvalid)
	}
	if len(body) > MaxBodyBytes {
		return Signal{}, fmt.Errorf("%w: body exceeds %d bytes", ErrInvalid, MaxBodyBytes)
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}

	now := time.Now().UTC()
	exp := now.Add(ttl)

	res, err := s.writer.ExecContext(ctx, `
		INSERT INTO signals (scope_id, sender, recipient, kind, body, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, scopeID, sender, recipient, kind, body, now.UnixNano(), exp.UnixNano())
	if err != nil {
		return Signal{}, err
	}
	seq, _ := res.LastInsertId()
	sig := Signal{
		Seq:       seq,
		ScopeID:   scopeID,
		Sender:    sender,
		Recipient: recipient,
		Kind:      kind,
		Body:      body,
		CreatedAt: now,
		ExpiresAt: exp,
	}

	s.notify(scopeID, sig)
	return sig, nil
}

func (s *Store) notify(scopeID string, sig Signal) {
	s.mu.Lock()
	cb := s.onSignal
	for ch := range s.subs[scopeID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
	if cb != nil {
		go cb(scopeID, sig)
	}
}

func (s *Store) subscribe(scopeID string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	if s.subs[scopeID] == nil {
		s.subs[scopeID] = make(map[chan struct{}]struct{})
	}
	s.subs[scopeID][ch] = struct{}{}
	s.mu.Unlock()

	unsub := func() {
		s.mu.Lock()
		if set, ok := s.subs[scopeID]; ok {
			delete(set, ch)
			if len(set) == 0 {
				delete(s.subs, scopeID)
			}
		}
		s.mu.Unlock()
	}
	return ch, unsub
}

// Read returns unexpired signals on ScopeID with seq > SinceSeq, optionally
// long-polling up to Wait via the in-memory notifier and acking directed signals.
func (s *Store) Read(ctx context.Context, in ReadIn) ([]Signal, int64, error) {
	scopeID := strings.TrimSpace(in.ScopeID)
	if scopeID == "" {
		return nil, 0, fmt.Errorf("%w: scope is required", ErrInvalid)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	actor := strings.TrimSpace(in.Actor)

	var (
		subCh chan struct{}
		unsub func()
	)
	if in.Wait > 0 {
		// Subscribe before querying so no signal sent between query and select is missed.
		subCh, unsub = s.subscribe(scopeID)
		defer unsub()
	}

	sigs, nextSeq, err := s.querySignals(ctx, scopeID, actor, in.SinceSeq, limit, in.Ack)
	if err != nil || len(sigs) > 0 || in.Wait <= 0 {
		return sigs, nextSeq, err
	}

	timer := time.NewTimer(in.Wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return []Signal{}, in.SinceSeq, ctx.Err()
		case <-timer.C:
			return []Signal{}, in.SinceSeq, nil
		case _, ok := <-subCh:
			if !ok {
				return []Signal{}, in.SinceSeq, nil
			}
			sigs, nextSeq, err = s.querySignals(ctx, scopeID, actor, in.SinceSeq, limit, in.Ack)
			if err != nil || len(sigs) > 0 {
				return sigs, nextSeq, err
			}
		}
	}
}

func (s *Store) querySignals(ctx context.Context, scopeID, actor string, sinceSeq int64, limit int, ack bool) ([]Signal, int64, error) {
	now := time.Now().UTC()
	nowNano := now.UnixNano()

	var (
		rows *sql.Rows
		err  error
	)
	if actor != "" {
		rows, err = s.reader.QueryContext(ctx, `
			SELECT seq, scope_id, sender, recipient, kind, body, acked_at, created_at, expires_at
			FROM signals
			WHERE scope_id = ?
			  AND seq > ?
			  AND expires_at > ?
			  AND (recipient = '*' OR LOWER(recipient) = LOWER(?) OR LOWER(sender) = LOWER(?))
			ORDER BY seq ASC
			LIMIT ?
		`, scopeID, sinceSeq, nowNano, actor, actor, limit)
	} else {
		rows, err = s.reader.QueryContext(ctx, `
			SELECT seq, scope_id, sender, recipient, kind, body, acked_at, created_at, expires_at
			FROM signals
			WHERE scope_id = ?
			  AND seq > ?
			  AND expires_at > ?
			ORDER BY seq ASC
			LIMIT ?
		`, scopeID, sinceSeq, nowNano, limit)
	}
	if err != nil {
		return nil, sinceSeq, err
	}
	defer rows.Close()

	out := []Signal{}
	nextSeq := sinceSeq
	var ackSeqs []int64
	for rows.Next() {
		sig, err := scanSignal(rows)
		if err != nil {
			return nil, sinceSeq, err
		}
		if sig.Seq > nextSeq {
			nextSeq = sig.Seq
		}
		if ack && actor != "" && sig.Recipient != RecipientBroadcast && strings.EqualFold(sig.Recipient, actor) && sig.AckedAt == nil {
			ackSeqs = append(ackSeqs, sig.Seq)
			t := now
			sig.AckedAt = &t
		}
		out = append(out, sig)
	}
	if err := rows.Err(); err != nil {
		return nil, sinceSeq, err
	}

	if len(ackSeqs) > 0 {
		placeholders := make([]string, len(ackSeqs))
		args := make([]any, 0, len(ackSeqs)+1)
		args = append(args, nowNano)
		for i, seq := range ackSeqs {
			placeholders[i] = "?"
			args = append(args, seq)
		}
		_, _ = s.writer.ExecContext(ctx,
			`UPDATE signals SET acked_at = ? WHERE acked_at IS NULL AND seq IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		)
	}
	return out, nextSeq, nil
}

// Get fetches a single signal by sequence number (used by signal_promote).
func (s *Store) Get(ctx context.Context, seq int64) (Signal, error) {
	row := s.reader.QueryRowContext(ctx, `
		SELECT seq, scope_id, sender, recipient, kind, body, acked_at, created_at, expires_at
		FROM signals
		WHERE seq = ?
	`, seq)
	sig, err := scanSignal(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Signal{}, ErrNotFound
	}
	return sig, err
}

// CloseScope shortens expires_at for all signals on scopeID so they reap shortly
// after an issue or epic transitions to a closed state.
func (s *Store) CloseScope(ctx context.Context, scopeID string, grace time.Duration) error {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID == "" {
		return nil
	}
	if grace <= 0 {
		grace = DefaultCloseGrace
	}
	cutoff := time.Now().UTC().Add(grace).UnixNano()
	_, err := s.writer.ExecContext(ctx, `
		UPDATE signals
		SET expires_at = ?
		WHERE scope_id = ? AND expires_at > ?
	`, cutoff, scopeID, cutoff)
	return err
}

// Reap deletes expired signals and directed signals acknowledged longer ago than ackGrace,
// then incrementally reclaims freed pages.
func (s *Store) Reap(ctx context.Context, now time.Time, ackGrace time.Duration) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ackGrace < 0 {
		ackGrace = DefaultAckGrace
	}
	nowNano := now.UnixNano()
	ackCutoff := now.Add(-ackGrace).UnixNano()
	res, err := s.writer.ExecContext(ctx, `
		DELETE FROM signals
		WHERE expires_at <= ?
		   OR (acked_at IS NOT NULL AND acked_at <= ?)
	`, nowNano, ackCutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		_, _ = s.writer.ExecContext(ctx, `PRAGMA incremental_vacuum(100)`)
	}
	return n, nil
}

// StartReaper starts a background goroutine that periodically reaps expired and acked signals
// until ctx is canceled.
func (s *Store) StartReaper(ctx context.Context, interval, ackGrace time.Duration) {
	if interval <= 0 {
		interval = DefaultReapInterval
	}
	if ackGrace <= 0 {
		ackGrace = DefaultAckGrace
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = s.Reap(ctx, time.Now().UTC(), ackGrace)
			}
		}
	}()
}

func scanSignal(scanner interface{ Scan(...any) error }) (Signal, error) {
	var (
		sig       Signal
		ackedNano sql.NullInt64
		createdNs int64
		expiresNs int64
	)
	if err := scanner.Scan(
		&sig.Seq, &sig.ScopeID, &sig.Sender, &sig.Recipient,
		&sig.Kind, &sig.Body, &ackedNano, &createdNs, &expiresNs,
	); err != nil {
		return Signal{}, err
	}
	if ackedNano.Valid {
		t := time.Unix(0, ackedNano.Int64).UTC()
		sig.AckedAt = &t
	}
	sig.CreatedAt = time.Unix(0, createdNs).UTC()
	sig.ExpiresAt = time.Unix(0, expiresNs).UTC()
	return sig, nil
}
