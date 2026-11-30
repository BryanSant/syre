-- Inline chat images (SYR-5FQ0H): image bytes sent by an agent (e.g. ACP image
-- content or Claude MCP screenshots) kept out of chat_events and served as thumbnails
-- through GET /api/{chats,tasks}/{id}/image?id=. seq is the chat event that first
-- carried it, so compaction drops it with the event; bytes counts toward the chat's
-- image budget.
CREATE TABLE chat_images (
    chat_id    TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    image_id   TEXT NOT NULL,
    seq        INTEGER NOT NULL,
    media_type TEXT NOT NULL,
    data       BLOB NOT NULL,
    bytes      INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, image_id)
);
CREATE INDEX idx_chat_images_seq ON chat_images(chat_id, seq);
