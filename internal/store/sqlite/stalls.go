package sqlite

import (
	"context"
	"time"
)

// Stall records (docs/design/stall-handling.md): one JSON document per agent chat.

func (s *SQLiteStore) PutSessionStall(ctx context.Context, chatID, stallJSON string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO session_stalls (chat_id, stall_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET stall_json = excluded.stall_json, updated_at = excluded.updated_at
	`, chatID, stallJSON, formatTime(at))
	return err
}

func (s *SQLiteStore) ListSessionStalls(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id, stall_json FROM session_stalls`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, js string
		if err := rows.Scan(&id, &js); err != nil {
			return nil, err
		}
		out[id] = js
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteSessionStall(ctx context.Context, chatID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session_stalls WHERE chat_id = ?`, chatID)
	return err
}
