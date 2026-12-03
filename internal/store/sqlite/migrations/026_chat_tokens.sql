-- SYR-11CYM: Persist cumulative session token totals on chat_sessions so
-- transcript pagination and retention compaction never lose session counts.
ALTER TABLE chat_sessions ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_sessions ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_sessions ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_sessions ADD COLUMN cache_create_tokens INTEGER NOT NULL DEFAULT 0;

UPDATE chat_sessions
SET
	input_tokens = COALESCE((SELECT SUM(COALESCE(json_extract(json, '$.usage.input_tokens'), 0)) FROM chat_events WHERE chat_id = chat_sessions.id AND kind = 'usage'), 0),
	output_tokens = COALESCE((SELECT SUM(COALESCE(json_extract(json, '$.usage.output_tokens'), 0)) FROM chat_events WHERE chat_id = chat_sessions.id AND kind = 'usage'), 0),
	cache_read_tokens = COALESCE((SELECT SUM(COALESCE(json_extract(json, '$.usage.cache_read_tokens'), 0)) FROM chat_events WHERE chat_id = chat_sessions.id AND kind = 'usage'), 0),
	cache_create_tokens = COALESCE((SELECT SUM(COALESCE(json_extract(json, '$.usage.cache_create_tokens'), 0)) FROM chat_events WHERE chat_id = chat_sessions.id AND kind = 'usage'), 0);
