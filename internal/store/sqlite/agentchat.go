package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

const (
	defaultChatEventLimit = 1000
	maxChatEventLimit     = 5000
	maxChatSearchMatches  = 5000
)

// AppendChatEvent stores one agent chat event. A duplicate (chat_id, seq) is
// ignored and reported as not inserted. The session's updated_at is bumped so
// the chat list keeps its most-recent-first order.
func (s *SQLiteStore) AppendChatEvent(ctx context.Context, e store.ChatEvent) (bool, error) {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	ts := FormatTime(e.CreatedAt)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := spoolGuard(ctx, tx); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO chat_events (chat_id, seq, turn_id, kind, json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, e.ChatID, e.Seq, e.TurnID, e.Kind, e.JSON, ts)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	// compact_next_at marks the oldest event retention has not looked at yet.
	if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET updated_at = ?1, compact_next_at = COALESCE(compact_next_at, ?1) WHERE id = ?2`, ts, e.ChatID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ListChatEvents returns a chat's events with seq > afterSeq in seq order.
func (s *SQLiteStore) ListChatEvents(ctx context.Context, chatID string, afterSeq int64, limit int) ([]store.ChatEvent, error) {
	return s.queryChatEvents(ctx, `
		SELECT chat_id, seq, turn_id, kind, json, created_at
		FROM chat_events WHERE chat_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?
	`, chatID, afterSeq, clampChatEventLimit(limit))
}

// ListChatEventsBefore returns up to limit of a chat's newest events with seq <
// beforeSeq (every event when beforeSeq <= 0), in seq order.
func (s *SQLiteStore) ListChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64, limit int) ([]store.ChatEvent, error) {
	limit = clampChatEventLimit(limit)
	if beforeSeq <= 0 {
		beforeSeq = math.MaxInt64
	}
	return s.queryChatEvents(ctx, `
		SELECT chat_id, seq, turn_id, kind, json, created_at FROM (
			SELECT chat_id, seq, turn_id, kind, json, created_at
			FROM chat_events WHERE chat_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?
		) ORDER BY seq ASC
	`, chatID, beforeSeq, limit)
}

// ListChatEventsAt returns up to limit of a chat's events starting at position offset
// (0 is the oldest stored event), in seq order.
func (s *SQLiteStore) ListChatEventsAt(ctx context.Context, chatID string, offset int64, limit int) ([]store.ChatEvent, error) {
	limit = clampChatEventLimit(limit)
	if offset < 0 {
		offset = 0
	}
	return s.queryChatEvents(ctx, `
		SELECT chat_id, seq, turn_id, kind, json, created_at
		FROM chat_events WHERE chat_id = ? ORDER BY seq ASC LIMIT ? OFFSET ?
	`, chatID, limit, offset)
}

// ChatEventSpan returns the first and last stored seq of a chat and how many events it has.
func (s *SQLiteStore) ChatEventSpan(ctx context.Context, chatID string) (store.ChatEventSpan, error) {
	var first, last sql.NullInt64
	var sp store.ChatEventSpan
	err := s.queryRow(ctx, `SELECT MIN(seq), MAX(seq), COUNT(*) FROM chat_events WHERE chat_id = ?`, chatID).
		Scan(&first, &last, &sp.Total)
	sp.FirstSeq, sp.LastSeq = first.Int64, last.Int64
	return sp, err
}

// CountChatEventsBefore returns how many of a chat's events have seq < beforeSeq.
func (s *SQLiteStore) CountChatEventsBefore(ctx context.Context, chatID string, beforeSeq int64) (int64, error) {
	var n int64
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_events WHERE chat_id = ? AND seq < ?`, chatID, beforeSeq).Scan(&n)
	return n, err
}

// SearchChatEvents scans a chat's stored events in seq order for a case-insensitive
// substring match over user text and agent prose (plus tool calls when includeTools is
// true). Uncoalesced message deltas of an in-flight turn are folded per message before
// matching, and repeated updates of the same tool call are counted once.
func (s *SQLiteStore) SearchChatEvents(ctx context.Context, chatID, query string, includeTools bool) (store.ChatEventSearchResult, error) {
	res := store.ChatEventSearchResult{Matches: []store.ChatEventMatch{}}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return res, nil
	}
	sqlQuery := `
		SELECT seq, turn_id, kind,
			CASE WHEN kind IN (?, ?, ?) THEN json ELSE '' END
		FROM chat_events WHERE chat_id = ? ORDER BY seq ASC
	`
	args := []any{protocol.EventUserMessage, protocol.EventMessage, protocol.EventMessageDelta, chatID}
	if includeTools {
		sqlQuery = `
			SELECT seq, turn_id, kind,
				CASE WHEN kind IN (?, ?, ?, ?) THEN json ELSE '' END
			FROM chat_events WHERE chat_id = ? ORDER BY seq ASC
		`
		args = []any{protocol.EventUserMessage, protocol.EventMessage, protocol.EventMessageDelta, protocol.EventToolCall, chatID}
	}
	rows, err := s.query(ctx, sqlQuery, args...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	search := &chatSearch{q: q, includeTools: includeTools}
	var offset int64
	for rows.Next() {
		var seq int64
		var turnID, raw string
		var kind protocol.ChatEventKind
		if err := rows.Scan(&seq, &turnID, &kind, &raw); err != nil {
			return res, err
		}
		pos := offset
		offset++
		if raw == "" {
			continue
		}
		var ev chatSearchPayload
		if json.Unmarshal([]byte(raw), &ev) != nil {
			continue
		}
		search.observe(store.ChatEventMatch{Seq: seq, Offset: pos, Kind: kind, TurnID: turnID}, &ev)
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	search.result(&res)
	return res, nil
}

// chatSearchPayload is the part of a stored chat event SearchChatEvents matches.
type chatSearchPayload struct {
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
	ToolCall  *struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Title  string `json:"title"`
		Input  string `json:"input"`
		Output string `json:"output"`
	} `json:"tool_call"`
}

// chatDeltaKey names one streamed message of a turn.
type chatDeltaKey struct {
	turnID    string
	messageID string
}

// chatDeltaAccum folds one streamed message's deltas, kept at its first delta's
// position.
type chatDeltaAccum struct {
	seq    int64
	offset int64
	turnID string
	text   strings.Builder
}

// chatSearch is the state SearchChatEvents accumulates while scanning a chat.
type chatSearch struct {
	q            string
	includeTools bool
	matches      []store.ChatEventMatch
	deltas       map[chatDeltaKey]*chatDeltaAccum
	matchedTools map[string]bool
}

// observe matches one decoded event at the position at; message deltas are
// folded for result to match.
func (cs *chatSearch) observe(at store.ChatEventMatch, ev *chatSearchPayload) {
	q := cs.q
	switch at.Kind {
	case protocol.EventUserMessage:
		if strings.Contains(strings.ToLower(ev.Text), q) {
			cs.matches = append(cs.matches, at)
		}
	case protocol.EventMessage:
		if cs.deltas != nil {
			delete(cs.deltas, chatDeltaKey{turnID: at.TurnID, messageID: ev.MessageID})
		}
		if strings.Contains(strings.ToLower(ev.Text), q) {
			cs.matches = append(cs.matches, at)
		}
	case protocol.EventMessageDelta:
		if cs.deltas == nil {
			cs.deltas = make(map[chatDeltaKey]*chatDeltaAccum)
		}
		k := chatDeltaKey{turnID: at.TurnID, messageID: ev.MessageID}
		acc := cs.deltas[k]
		if acc == nil {
			acc = &chatDeltaAccum{seq: at.Seq, offset: at.Offset, turnID: at.TurnID}
			cs.deltas[k] = acc
		}
		acc.text.WriteString(ev.Text)
	case protocol.EventToolCall:
		cs.observeToolCall(at, ev)
	case protocol.EventSessionReady, protocol.EventStatus, protocol.EventThoughtDelta, protocol.EventPlan,
		protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage, protocol.EventRateLimit,
		protocol.EventTurnEnd, protocol.EventSubagent, protocol.EventJob, protocol.EventError,
		protocol.EventTitle, protocol.EventNotice, protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched, protocol.EventContinued:
	}
}

// observeToolCall matches a tool call's title, name, input and output, counting
// each tool call id once.
func (cs *chatSearch) observeToolCall(at store.ChatEventMatch, ev *chatSearchPayload) {
	if !cs.includeTools || ev.ToolCall == nil {
		return
	}
	q := cs.q
	tc := ev.ToolCall
	if tc.ID != "" && cs.matchedTools[tc.ID] {
		return
	}
	if strings.Contains(strings.ToLower(tc.Title), q) ||
		strings.Contains(strings.ToLower(tc.Name), q) ||
		strings.Contains(strings.ToLower(tc.Input), q) ||
		strings.Contains(strings.ToLower(tc.Output), q) {
		if tc.ID != "" {
			if cs.matchedTools == nil {
				cs.matchedTools = make(map[string]bool)
			}
			cs.matchedTools[tc.ID] = true
		}
		cs.matches = append(cs.matches, at)
	}
}

// result matches the folded message deltas, orders the matches by seq when
// any were added, and fills res with the total and the last
// maxChatSearchMatches matches.
func (cs *chatSearch) result(res *store.ChatEventSearchResult) {
	matches := cs.matches
	addedDeltas := false
	for _, acc := range cs.deltas {
		if strings.Contains(strings.ToLower(acc.text.String()), cs.q) {
			matches = append(matches, store.ChatEventMatch{Seq: acc.seq, Offset: acc.offset, Kind: protocol.EventMessageDelta, TurnID: acc.turnID})
			addedDeltas = true
		}
	}
	if addedDeltas {
		slices.SortFunc(matches, func(a, b store.ChatEventMatch) int { return cmp.Compare(a.Seq, b.Seq) })
	}
	res.Total = len(matches)
	if len(matches) > maxChatSearchMatches {
		matches = matches[len(matches)-maxChatSearchMatches:]
		res.Truncated = true
	}
	if matches != nil {
		res.Matches = matches
	}
}

func clampChatEventLimit(limit int) int {
	if limit <= 0 {
		return defaultChatEventLimit
	}
	return min(limit, maxChatEventLimit)
}

func (s *SQLiteStore) queryChatEvents(ctx context.Context, query string, args ...any) ([]store.ChatEvent, error) {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.ChatEvent
	for rows.Next() {
		var e store.ChatEvent
		var ts string
		if err := rows.Scan(&e.ChatID, &e.Seq, &e.TurnID, &e.Kind, &e.JSON, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = ParseTime(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MaxChatEventSeq returns the highest stored seq of a chat (0 when it has none).
func (s *SQLiteStore) MaxChatEventSeq(ctx context.Context, chatID string) (int64, error) {
	var n sql.NullInt64
	if err := s.queryRow(ctx, `SELECT MAX(seq) FROM chat_events WHERE chat_id = ?`, chatID).Scan(&n); err != nil {
		return 0, err
	}
	return n.Int64, nil
}

// CoalesceChatTurn folds a finished turn's streamed deltas so storage stays small:
//
//   - a message's deltas are deleted when the turn has its EventMessage (same
//     message_id); otherwise they are folded into one EventMessage stored at the
//     message's first delta's seq (a message cut off by an interrupt keeps its text);
//   - thought deltas are folded into a single thought_delta at the first one's seq.
func (s *SQLiteStore) CoalesceChatTurn(ctx context.Context, chatID, turnID string) error {
	if turnID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_events
		WHERE chat_id = ? AND turn_id = ? AND kind = ?
		  AND COALESCE(json_extract(json, '$.message_id'), '') IN (
		      SELECT COALESCE(json_extract(json, '$.message_id'), '') FROM chat_events
		      WHERE chat_id = ? AND turn_id = ? AND kind = ?)`,
		chatID, turnID, protocol.EventMessageDelta, chatID, turnID, protocol.EventMessage); err != nil {
		return err
	}
	if err := foldDeltas(ctx, tx, chatID, turnID, protocol.EventMessageDelta, protocol.EventMessage, true); err != nil {
		return err
	}
	if err := foldDeltas(ctx, tx, chatID, turnID, protocol.EventThoughtDelta, protocol.EventThoughtDelta, false); err != nil {
		return err
	}
	return tx.Commit()
}

// deltaRow is one stored delta event.
type deltaRow struct {
	seq int64
	raw string
}

// foldDeltas concatenates the text of a turn's deltaKind events into the first one
// (rewritten as kind intoKind) and deletes the rest; byMessage folds each message_id's
// deltas on their own.
func foldDeltas(ctx context.Context, tx *sql.Tx, chatID, turnID string, deltaKind, intoKind protocol.ChatEventKind, byMessage bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT seq, json, COALESCE(json_extract(json, '$.message_id'), '') FROM chat_events
		WHERE chat_id = ? AND turn_id = ? AND kind = ? ORDER BY seq ASC`, chatID, turnID, deltaKind)
	if err != nil {
		return err
	}
	var order []string
	groups := map[string][]deltaRow{}
	for rows.Next() {
		var r deltaRow
		var msgID string
		if err := rows.Scan(&r.seq, &r.raw, &msgID); err != nil {
			_ = rows.Close()
			return err
		}
		if !byMessage {
			msgID = ""
		}
		if _, ok := groups[msgID]; !ok {
			order = append(order, msgID)
		}
		groups[msgID] = append(groups[msgID], r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range order {
		if err := foldDeltaGroup(ctx, tx, chatID, groups[id], intoKind); err != nil {
			return err
		}
	}
	return nil
}

// foldDeltaGroup rewrites the first of all as one intoKind event carrying every delta's
// text and images, and deletes the others.
func foldDeltaGroup(ctx context.Context, tx *sql.Tx, chatID string, all []deltaRow, intoKind protocol.ChatEventKind) error {
	if len(all) == 0 {
		return nil
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(all[0].raw), &first); err != nil {
		return err
	}
	if len(all) == 1 && first["kind"] == string(intoKind) {
		return nil
	}
	var text strings.Builder
	var imgs []protocol.AgentImage
	var lastAt string
	for _, r := range all {
		var ev struct {
			At     string                `json:"at"`
			Text   string                `json:"text"`
			Images []protocol.AgentImage `json:"images"`
		}
		if json.Unmarshal([]byte(r.raw), &ev) == nil {
			text.WriteString(ev.Text)
			imgs = append(imgs, ev.Images...)
			if ev.At != "" {
				lastAt = ev.At
			}
		}
	}
	first["kind"] = intoKind
	first["text"] = text.String()
	if lastAt != "" {
		if firstAt, _ := first["at"].(string); firstAt != "" && lastAt != firstAt {
			first["ended_at"] = lastAt
		}
	}
	if len(imgs) > 0 {
		first["images"] = imgs
	}
	b, err := json.Marshal(first)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_events SET kind = ?, json = ? WHERE chat_id = ? AND seq = ?`,
		intoKind, string(b), chatID, all[0].seq); err != nil {
		return err
	}
	if len(all) == 1 {
		return nil
	}
	del, err := tx.PrepareContext(ctx, `DELETE FROM chat_events WHERE chat_id = ? AND seq = ?`)
	if err != nil {
		return err
	}
	defer del.Close()
	for _, r := range all[1:] {
		if _, err := del.ExecContext(ctx, chatID, r.seq); err != nil {
			return err
		}
	}
	return nil
}

// UpsertAgentAccount inserts or replaces a subscription's last probe.
func (s *SQLiteStore) UpsertAgentAccount(ctx context.Context, a store.AgentAccountRecord) error {
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = time.Now().UTC()
	}
	_, err := s.exec(ctx, `
		INSERT INTO agent_accounts (account_id, worker_id, json, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET worker_id = excluded.worker_id, json = excluded.json, updated_at = excluded.updated_at
	`, a.AccountID, a.WorkerID, a.JSON, FormatTime(a.UpdatedAt))
	return err
}

// ListAgentAccounts lists every subscription's last probe.
func (s *SQLiteStore) ListAgentAccounts(ctx context.Context) ([]store.AgentAccountRecord, error) {
	rows, err := s.query(ctx, `SELECT worker_id, account_id, json, updated_at FROM agent_accounts ORDER BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.AgentAccountRecord
	for rows.Next() {
		var a store.AgentAccountRecord
		var ts string
		if err := rows.Scan(&a.WorkerID, &a.AccountID, &a.JSON, &ts); err != nil {
			return nil, err
		}
		a.UpdatedAt = ParseTime(ts)
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpsertChatToolDetail merges a tool call's detail into its row, within the chat's
// budget (SYR-3K9GB).
func (s *SQLiteStore) UpsertChatToolDetail(ctx context.Context, d store.ChatToolDetail, budget int64) (bool, error) {
	if d.UpdatedAt.IsZero() {
		d.UpdatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var (
		input, files string
		trunc        bool
		oldBytes     int64
		exists       = true
	)
	err = tx.QueryRowContext(ctx, `SELECT input, input_truncated, files_json, bytes FROM chat_tool_details WHERE chat_id = ? AND tool_call_id = ?`,
		d.ChatID, d.ToolCallID).Scan(&input, &trunc, &files, &oldBytes)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		exists = false
	case err != nil:
		return false, err
	}
	if d.Input != "" {
		input, trunc = d.Input, d.InputTruncated
	}
	if d.FilesJSON != "" {
		files = d.FilesJSON
	}
	if d.Input == "" && d.FilesJSON == "" {
		return exists, nil
	}
	size := int64(len(input) + len(files))
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM chat_tool_details WHERE chat_id = ?`, d.ChatID).Scan(&total); err != nil {
		return false, err
	}
	if total-oldBytes+size > budget {
		return exists, nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_tool_details (chat_id, tool_call_id, seq, input, input_truncated, files_json, bytes, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat_id, tool_call_id) DO UPDATE SET
			input = excluded.input, input_truncated = excluded.input_truncated,
			files_json = excluded.files_json, bytes = excluded.bytes, updated_at = excluded.updated_at
	`, d.ChatID, d.ToolCallID, d.Seq, input, BoolInt(trunc), files, size, FormatTime(d.UpdatedAt)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// GetChatToolDetail returns a tool call's stored detail.
func (s *SQLiteStore) GetChatToolDetail(ctx context.Context, chatID, toolCallID string) (store.ChatToolDetail, error) {
	d := store.ChatToolDetail{ChatID: chatID, ToolCallID: toolCallID}
	var at string
	err := s.queryRow(ctx, `SELECT seq, input, input_truncated, files_json, updated_at FROM chat_tool_details WHERE chat_id = ? AND tool_call_id = ?`,
		chatID, toolCallID).Scan(&d.Seq, &d.Input, &d.InputTruncated, &d.FilesJSON, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return d, store.ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.UpdatedAt = ParseTime(at)
	return d, nil
}

// HasChatToolDetail reports whether a tool call has stored detail.
func (s *SQLiteStore) HasChatToolDetail(ctx context.Context, chatID, toolCallID string) (bool, error) {
	var n int
	err := s.queryRow(ctx, `SELECT 1 FROM chat_tool_details WHERE chat_id = ? AND tool_call_id = ?`, chatID, toolCallID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PutChatImage stores an inline chat image within the chat's byte budget (SYR-5FQ0H).
func (s *SQLiteStore) PutChatImage(ctx context.Context, img store.ChatImage, budget int64) (bool, error) {
	if img.ChatID == "" || img.ImageID == "" || len(img.Data) == 0 {
		return false, nil
	}
	if img.CreatedAt.IsZero() {
		img.CreatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM chat_images WHERE chat_id = ? AND image_id = ?`, img.ChatID, img.ImageID).Scan(&existing); err == nil {
		return true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	size := int64(len(img.Data))
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM chat_images WHERE chat_id = ?`, img.ChatID).Scan(&total); err != nil {
		return false, err
	}
	if total+size > budget {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_images (chat_id, image_id, seq, media_type, data, bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, img.ChatID, img.ImageID, img.Seq, img.MediaType, img.Data, size, FormatTime(img.CreatedAt)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// GetChatImage returns a stored inline chat image.
func (s *SQLiteStore) GetChatImage(ctx context.Context, chatID, imageID string) (store.ChatImage, error) {
	img := store.ChatImage{ChatID: chatID, ImageID: imageID}
	var at string
	err := s.queryRow(ctx, `SELECT seq, media_type, data, created_at FROM chat_images WHERE chat_id = ? AND image_id = ?`,
		chatID, imageID).Scan(&img.Seq, &img.MediaType, &img.Data, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return img, store.ErrNotFound
	}
	if err != nil {
		return img, err
	}
	img.CreatedAt = ParseTime(at)
	return img, nil
}
