-- Track how a chat session's title was set ('default', 'prompt', 'agent', 'user')
-- so blank chats auto-title on their first prompt and upgrade to agent-suggested
-- titles without ever overwriting explicit user or ticket titles.
ALTER TABLE chat_sessions ADD COLUMN title_source TEXT NOT NULL DEFAULT '';

UPDATE chat_sessions
SET title_source = 'default'
WHERE title_source = ''
  AND fleet_tools = 0
  AND ticket_id = ''
  AND LOWER(TRIM(title)) IN ('', 'new chat', 'new session');
