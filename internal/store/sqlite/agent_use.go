package sqlite

import (
	"context"
	"time"
)

// agentUseQuery counts sessions and user chat turns per agent since a time (twice).
const agentUseQuery = `
		SELECT agent, COUNT(*) FROM tasks
		 WHERE created_at >= ? AND agent NOT IN ('', 'shell') AND origin != 'scratch'
		 GROUP BY agent
		UNION ALL
		SELECT cs.agent, COUNT(*) FROM chat_messages m JOIN chat_sessions cs ON cs.id = m.session_id
		 WHERE m.created_at >= ? AND m.role = 'user' AND cs.agent != ''
		 GROUP BY cs.agent`

// AgentUse implements store.Store: sessions started per agent (no shells, no scratch
// sessions) plus the user's turns in agent chats, since a time (SYR-EJN4F).
func (s *SQLiteStore) AgentUse(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.query(ctx, agentUseQuery, FormatTime(since), FormatTime(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var agent string
		var n int
		if err := rows.Scan(&agent, &n); err != nil {
			return nil, err
		}
		out[agent] += n
	}
	return out, rows.Err()
}
