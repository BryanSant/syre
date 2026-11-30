-- Tool call detail (SYR-3K9GB, SYR-4BX4X): an edit call's full input and the files it
-- changed (before/after snapshots, JSON), kept out of chat_events and served when a
-- viewer opens. seq is the chat event that first carried it, so compaction drops it
-- with the tool-call events; bytes counts toward the chat's detail budget.
CREATE TABLE chat_tool_details (
    chat_id         TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    tool_call_id    TEXT NOT NULL,
    seq             INTEGER NOT NULL,
    input           TEXT NOT NULL DEFAULT '',
    input_truncated INTEGER NOT NULL DEFAULT 0,
    files_json      TEXT NOT NULL DEFAULT '',
    bytes           INTEGER NOT NULL DEFAULT 0,
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (chat_id, tool_call_id)
);
CREATE INDEX idx_chat_tool_details_seq ON chat_tool_details(chat_id, seq);
