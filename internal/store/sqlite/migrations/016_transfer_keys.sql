-- Fleet transfer channel keys and grants (SYR-DRQAZ, docs/design/transfer-channel.md).
-- transfer_keys holds each machine's daemon public key (from worker.hello); the private
-- key never leaves the machine. transfer_grants records every grant the hub signed:
-- one sender key (sender_key, a SHA256 fingerprint), one receiver, an expiry, spent at
-- most once (used_at). Removing a machine deletes its key and revokes its grants.

CREATE TABLE transfer_keys (
    worker_id      TEXT PRIMARY KEY,
    public_key     TEXT NOT NULL,
    fingerprint    TEXT NOT NULL,
    registered_at  TEXT NOT NULL,
    rotated_at     TEXT
);

CREATE TABLE transfer_grants (
    transfer_id    TEXT PRIMARY KEY,
    from_worker    TEXT NOT NULL,
    to_worker      TEXT NOT NULL,
    sender_key     TEXT NOT NULL,
    kind           TEXT NOT NULL,
    dest           TEXT NOT NULL,
    max_bytes      INTEGER NOT NULL,
    issued_at      TEXT NOT NULL,
    not_after      TEXT NOT NULL,
    used_at        TEXT,
    revoked_at     TEXT,
    revoked_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_transfer_grants_from ON transfer_grants(from_worker, used_at, revoked_at);
CREATE INDEX idx_transfer_grants_to ON transfer_grants(to_worker, used_at, revoked_at);
CREATE INDEX idx_transfer_grants_issued ON transfer_grants(issued_at);
