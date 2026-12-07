-- The snapshot domain's tables (internal/snapshot; docs/design/snapshots.md). Chats,
-- repos, projects, issues and machines are other domains' and named by id only: no
-- foreign keys or joins to their tables. The 30-day event compaction never touches these
-- rows; the domain's own retention step reaps them (with the chat, its repo or project,
-- and 90 days after the chat's issue's work landed).

-- A chat whose turns are snapshotted: the turn counter its snapshots are named by.
CREATE TABLE snapshot_chats (
    chat_id      TEXT PRIMARY KEY,
    chat_sid     TEXT NOT NULL UNIQUE,
    project_id   TEXT NOT NULL DEFAULT '',
    issue_id     TEXT NOT NULL DEFAULT '',
    machine_id   TEXT NOT NULL DEFAULT '',
    next_seq     INTEGER NOT NULL DEFAULT 1,
    checkouts_json TEXT NOT NULL DEFAULT '[]',  -- [{repo_id, repo, dir}]: the checkouts Syre restored for it (a fork's, a machine switch's)
    delivered_at TEXT,                          -- its issue's work landed: the retention clock
    created_at   TEXT NOT NULL
);
CREATE INDEX idx_snapshot_chats_issue ON snapshot_chats(issue_id);
CREATE INDEX idx_snapshot_chats_project ON snapshot_chats(project_id);
CREATE INDEX idx_snapshot_chats_delivered ON snapshot_chats(delivered_at) WHERE delivered_at IS NOT NULL;

-- One turn's snapshots of one repo.
CREATE TABLE turn_snapshots (
    id            TEXT PRIMARY KEY,
    chat_id       TEXT NOT NULL REFERENCES snapshot_chats(chat_id) ON DELETE CASCADE,
    turn_id       TEXT NOT NULL DEFAULT '',
    seq           INTEGER NOT NULL,
    repo_id       TEXT NOT NULL,
    repo          TEXT NOT NULL,
    machine_id    TEXT NOT NULL,
    source        TEXT NOT NULL DEFAULT '',     -- the repository on the machine holding the objects
    checkout      TEXT NOT NULL DEFAULT '',     -- the checkout the turn worked in
    base_sha      TEXT NOT NULL DEFAULT '',
    before_sha    TEXT NOT NULL DEFAULT '',
    before_head   TEXT NOT NULL DEFAULT '',
    after_sha     TEXT NOT NULL DEFAULT '',
    after_head    TEXT NOT NULL DEFAULT '',
    state         TEXT NOT NULL CHECK (state IN ('pending', 'stored', 'failed', 'none')),
    error         TEXT NOT NULL DEFAULT '',
    files_changed INTEGER NOT NULL DEFAULT 0,
    insertions    INTEGER NOT NULL DEFAULT 0,
    deletions     INTEGER NOT NULL DEFAULT 0,
    files_json    TEXT NOT NULL DEFAULT '[]',   -- [{path, old_path, status, old_blob, new_blob, ...}]
    skipped_json  TEXT NOT NULL DEFAULT '[]',   -- [{path, size, reason}]
    pull_id       TEXT NOT NULL DEFAULT '',     -- the pull last asked of the machine
    bundle        TEXT NOT NULL DEFAULT '',     -- the digest of the bundle it sent
    created_at    TEXT NOT NULL,
    stored_at     TEXT,
    UNIQUE (chat_id, seq, repo_id)
);
CREATE INDEX idx_turn_snapshots_state ON turn_snapshots(state, machine_id);
CREATE INDEX idx_turn_snapshots_pull ON turn_snapshots(pull_id) WHERE pull_id != '';
CREATE INDEX idx_turn_snapshots_repo ON turn_snapshots(repo_id);

-- A chat forked from another's turn.
CREATE TABLE snapshot_forks (
    chat_id      TEXT PRIMARY KEY,
    from_chat_id TEXT NOT NULL,
    from_seq     INTEGER NOT NULL,
    machine_id   TEXT NOT NULL,
    native       INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL
);

-- A chat's next prompt's raw-tail history (a fork's that could not fork the agent's
-- session, a machine switch's that could not move it), taken once.
CREATE TABLE snapshot_preambles (
    chat_id    TEXT PRIMARY KEY,
    preamble   TEXT NOT NULL,
    created_at TEXT NOT NULL
);

-- A repo's snapshot settings (a person's).
CREATE TABLE snapshot_repo_settings (
    repo_id TEXT PRIMARY KEY,
    direct  INTEGER NOT NULL DEFAULT 0          -- snapshot chats in people's own checkouts too
);
