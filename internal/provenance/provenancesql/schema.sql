-- The provenance domain's tables (internal/provenance; docs/design/provenance.md). Repos,
-- projects, issues, tasks and chats are other domains' and named by id (and sid) only: no
-- foreign keys or joins to their tables. Nothing compacts these rows: they go with their
-- repo or project, and outlive the turn snapshots and chat events they were computed from.

-- A merge delivery landed: who delivered what, as it was when it landed.
CREATE TABLE provenance_merges (
    id             TEXT PRIMARY KEY,
    event_id       INTEGER NOT NULL DEFAULT 0,   -- the MergeLanded event's outbox id
    repo_id        TEXT NOT NULL,
    project_id     TEXT NOT NULL DEFAULT '',
    commit_sha     TEXT NOT NULL DEFAULT '',     -- the merged commit ('': the forge did not say)
    branch         TEXT NOT NULL DEFAULT '',
    issue_id       TEXT NOT NULL DEFAULT '',
    issue_sid      TEXT NOT NULL DEFAULT '',
    issue_title    TEXT NOT NULL DEFAULT '',
    task_id        TEXT NOT NULL DEFAULT '',
    task_sid       TEXT NOT NULL DEFAULT '',
    chat_id        TEXT NOT NULL DEFAULT '',     -- the chat that did the work last
    chat_sid       TEXT NOT NULL DEFAULT '',
    chats_json     TEXT NOT NULL DEFAULT '[]',   -- every chat that did the work, oldest first
    agent          TEXT NOT NULL DEFAULT '',
    model          TEXT NOT NULL DEFAULT '',
    summary        TEXT NOT NULL DEFAULT '',     -- the issue's resolution (else the task's summary)
    decisions_json TEXT NOT NULL DEFAULT '[]',   -- the issue's pinned decisions: [{id, author, body, at}]
    machine_id     TEXT NOT NULL DEFAULT '',     -- where the work ran
    state          TEXT NOT NULL CHECK (state IN ('pending', 'recorded', 'failed')),
    source         TEXT NOT NULL DEFAULT '' CHECK (source IN ('', 'commit', 'snapshots', 'none')),
    from_sha       TEXT NOT NULL DEFAULT '',     -- the delivered range the hunks were computed on
    to_sha         TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    merged_at      TEXT NOT NULL,
    recorded_at    TEXT
);
CREATE UNIQUE INDEX idx_provenance_merges_commit ON provenance_merges(repo_id, commit_sha) WHERE commit_sha != '';
CREATE UNIQUE INDEX idx_provenance_merges_event ON provenance_merges(event_id) WHERE event_id != 0;
CREATE INDEX idx_provenance_merges_issue ON provenance_merges(repo_id, issue_sid);
CREATE INDEX idx_provenance_merges_chat ON provenance_merges(repo_id, chat_sid);
CREATE INDEX idx_provenance_merges_state ON provenance_merges(state, machine_id);
CREATE INDEX idx_provenance_merges_project ON provenance_merges(project_id);

-- A run of lines a merge added to a file that one turn wrote (seq 0: no turn's).
CREATE TABLE provenance_hunks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    merge_id    TEXT NOT NULL REFERENCES provenance_merges(id) ON DELETE CASCADE,
    repo_id     TEXT NOT NULL,
    path        TEXT NOT NULL,
    start_line  INTEGER NOT NULL,                -- in the merge's to_sha
    line_count  INTEGER NOT NULL,
    chat_id     TEXT NOT NULL DEFAULT '',
    chat_sid    TEXT NOT NULL DEFAULT '',
    seq         INTEGER NOT NULL DEFAULT 0,      -- the turn (the snapshot domain's seq)
    turn_id     TEXT NOT NULL DEFAULT '',
    agent       TEXT NOT NULL DEFAULT '',
    model       TEXT NOT NULL DEFAULT '',
    prompt      TEXT NOT NULL DEFAULT '',        -- the start of the turn's user prompt
    hunk_hash   TEXT NOT NULL,                   -- sha256 of the normalized lines
    lines_json  TEXT NOT NULL DEFAULT '[]',      -- per-line fingerprints ('' for a trivial line)
    before_json TEXT NOT NULL DEFAULT '[]',      -- fingerprints of up to 3 lines before
    after_json  TEXT NOT NULL DEFAULT '[]',      -- and after
    merged_at   TEXT NOT NULL
);
CREATE INDEX idx_provenance_hunks_path ON provenance_hunks(repo_id, path, merged_at);
CREATE INDEX idx_provenance_hunks_merge ON provenance_hunks(merge_id, path, start_line);
CREATE INDEX idx_provenance_hunks_hash ON provenance_hunks(repo_id, path, hunk_hash);

-- The work's review comments when it landed (the review domain's inline comments that were
-- sent, outdated or resolved), anchored to their file and lines.
CREATE TABLE provenance_comments (
    merge_id    TEXT NOT NULL REFERENCES provenance_merges(id) ON DELETE CASCADE,
    comment_id  TEXT NOT NULL,
    comment_sid TEXT NOT NULL DEFAULT '',
    repo_id     TEXT NOT NULL,
    path        TEXT NOT NULL,
    side        TEXT NOT NULL CHECK (side IN ('old', 'new', 'file')),
    line_start  INTEGER NOT NULL DEFAULT 0,      -- the lines it was written on, of commit_sha
    line_end    INTEGER NOT NULL DEFAULT 0,
    commit_sha  TEXT NOT NULL DEFAULT '',
    start_line  INTEGER NOT NULL DEFAULT 0,      -- those lines in the merge's to_sha (0: not there)
    end_line    INTEGER NOT NULL DEFAULT 0,
    author      TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL DEFAULT '',        -- the start of its text
    round       INTEGER NOT NULL DEFAULT 0,      -- the review round that sent it (0: never sent)
    status      TEXT NOT NULL CHECK (status IN ('sent', 'outdated', 'resolved')),
    created_at  TEXT NOT NULL,
    PRIMARY KEY (merge_id, comment_id)
);
CREATE INDEX idx_provenance_comments_path ON provenance_comments(merge_id, path);
CREATE INDEX idx_provenance_comments_repo ON provenance_comments(repo_id);

-- A repo's provenance settings (a person's).
CREATE TABLE provenance_repo_settings (
    repo_id  TEXT PRIMARY KEY,
    trailers INTEGER NOT NULL DEFAULT 1          -- direct merges and auto-commits carry Syre-Issue / Syre-Chat
);
