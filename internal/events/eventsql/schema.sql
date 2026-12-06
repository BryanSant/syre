-- The event bus's durable outbox (internal/events; docs/design/modules.md, "Events").
-- Applied beside the base schema; edited in place like it.
--
-- One row per published event. handled_json lists the subscribers that handled it;
-- delivered_at is set once every subscriber did (or, with dead set, when the bus gave
-- up after too many failed attempts). next_at is when the next attempt is due.
CREATE TABLE event_outbox (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    type         TEXT NOT NULL,
    payload      TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    attempts     INTEGER NOT NULL DEFAULT 0,
    next_at      TEXT NOT NULL,
    last_error   TEXT NOT NULL DEFAULT '',
    handled_json TEXT NOT NULL DEFAULT '[]',
    delivered_at TEXT,
    dead         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_event_outbox_due ON event_outbox(next_at) WHERE delivered_at IS NULL;
CREATE INDEX idx_event_outbox_delivered ON event_outbox(delivered_at) WHERE delivered_at IS NOT NULL;
