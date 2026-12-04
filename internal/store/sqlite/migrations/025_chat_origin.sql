-- SYR-2HEVD: Track chat session ownership (origin & parent_chat_id) so
-- Orchestrator/autopilot/review-managed chats are distinguishable from direct chats.
ALTER TABLE chat_sessions ADD COLUMN origin TEXT NOT NULL DEFAULT '';
ALTER TABLE chat_sessions ADD COLUMN parent_chat_id TEXT NOT NULL DEFAULT '';
