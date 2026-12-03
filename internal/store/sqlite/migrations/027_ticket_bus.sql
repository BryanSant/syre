-- Ticket bus & audit log extensions (docs/design/work.md):
--   - slug and assignee on tickets; generalized lease holder fields (fleet vs external)
--   - typed comments (note, progress, decision, question, answer, resolution) with supersedes & session_id
--   - append-only ticket_events table for auditability and cursorable consumption

ALTER TABLE tickets ADD COLUMN slug TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN assignee TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN lease_holder_type TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN lease_actor TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN lease_session_id TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_tickets_lease_session ON tickets(lease_session_id) WHERE lease_session_id != '';
CREATE INDEX idx_tickets_assignee ON tickets(assignee) WHERE assignee != '';

ALTER TABLE ticket_comments ADD COLUMN kind TEXT NOT NULL DEFAULT 'note';
ALTER TABLE ticket_comments ADD COLUMN supersedes TEXT NOT NULL DEFAULT '';
ALTER TABLE ticket_comments ADD COLUMN session_id TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_ticket_comments_kind ON ticket_comments(ticket_id, kind, created_at ASC);

CREATE TABLE ticket_events (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    ticket_id    TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    actor        TEXT NOT NULL DEFAULT '',
    session_id   TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at   TEXT NOT NULL
);

CREATE INDEX idx_ticket_events_ticket_seq ON ticket_events(ticket_id, seq);
