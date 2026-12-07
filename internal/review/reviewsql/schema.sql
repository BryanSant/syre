-- The review domain's tables (internal/review; docs/design/review.md). Issues, tasks,
-- chats, repos and projects are other domains' and named by id only: no foreign keys or
-- joins to their tables. A subject is an issue (subject_kind 'issue') or a task without one
-- ('task'). Rows go with their project (work.project_deleted); comments and seen files with
-- their repo (work.repo_deleted).

-- One verdict on a subject's work, a person's or a cross-reviewer's, numbered per subject.
CREATE TABLE review_rounds (
    id               TEXT PRIMARY KEY,
    subject_kind     TEXT NOT NULL CHECK (subject_kind IN ('issue', 'task')),
    subject_id       TEXT NOT NULL,
    project_id       TEXT NOT NULL DEFAULT '',
    issue_id         TEXT NOT NULL DEFAULT '',
    task_id          TEXT NOT NULL DEFAULT '',
    chat_id          TEXT NOT NULL DEFAULT '',     -- the author's chat it reviewed
    round            INTEGER NOT NULL,
    reviewer         TEXT NOT NULL CHECK (reviewer IN ('person', 'agent')),
    reviewer_chat_id TEXT NOT NULL DEFAULT '',     -- an agent reviewer's chat
    reviewer_agent   TEXT NOT NULL DEFAULT '',
    decided_by       TEXT NOT NULL DEFAULT '',
    verdict          TEXT NOT NULL CHECK (verdict IN ('pending', 'approved', 'changes_requested', 'failed')),
    note             TEXT NOT NULL DEFAULT '',
    heads_json       TEXT NOT NULL DEFAULT '[]',   -- [{repo_id, repo, commit, head}]: what it reviewed
    guide_id         TEXT NOT NULL DEFAULT '',
    comments         INTEGER NOT NULL DEFAULT 0,   -- inline comments sent with it
    digest_json      TEXT NOT NULL DEFAULT '',     -- a cross-reviewed run's digest: ends the run after the verdict
    summary          TEXT NOT NULL DEFAULT '',     -- and its summary
    created_at       TEXT NOT NULL,
    decided_at       TEXT,
    UNIQUE (subject_kind, subject_id, round)
);
CREATE INDEX idx_review_rounds_pending ON review_rounds(reviewer_chat_id) WHERE verdict = 'pending';
CREATE INDEX idx_review_rounds_project ON review_rounds(project_id);

-- A Change Guide: an agent's ordered walk through (a part of) the change.
CREATE TABLE review_guides (
    id               TEXT PRIMARY KEY,
    subject_kind     TEXT NOT NULL CHECK (subject_kind IN ('issue', 'task')),
    subject_id       TEXT NOT NULL,
    project_id       TEXT NOT NULL DEFAULT '',
    round            INTEGER NOT NULL,             -- the round it was written for
    source           TEXT NOT NULL CHECK (source IN ('cross_review', 'on_demand')),
    state            TEXT NOT NULL CHECK (state IN ('pending', 'ready', 'failed')),
    reviewer_chat_id TEXT NOT NULL DEFAULT '',
    reviewer_agent   TEXT NOT NULL DEFAULT '',
    ranges_json      TEXT NOT NULL DEFAULT '[]',   -- [{repo_id, repo, from, to}]: what it explains
    since_verdict    INTEGER NOT NULL DEFAULT 0,   -- the ranges start at the last verdict's heads
    summary          TEXT NOT NULL DEFAULT '',
    sections_json    TEXT NOT NULL DEFAULT '[]',   -- [{title, rationale, refs: [{repo, path, start, end}]}]
    structured       INTEGER NOT NULL DEFAULT 0,   -- 0: no valid guide block; summary is the plain answer
    error            TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    finished_at      TEXT
);
CREATE INDEX idx_review_guides_subject ON review_guides(subject_kind, subject_id, created_at);
CREATE INDEX idx_review_guides_pending ON review_guides(reviewer_chat_id) WHERE state = 'pending';
CREATE INDEX idx_review_guides_project ON review_guides(project_id);

-- A file a person has seen as its blob was then; a new blob makes it unseen again.
CREATE TABLE review_seen (
    subject_kind TEXT NOT NULL,
    subject_id   TEXT NOT NULL,
    reviewer     TEXT NOT NULL,
    repo_id      TEXT NOT NULL,
    path         TEXT NOT NULL,
    project_id   TEXT NOT NULL DEFAULT '',
    blob         TEXT NOT NULL DEFAULT '',         -- '' a deleted file
    commit_sha   TEXT NOT NULL DEFAULT '',         -- the snapshot it was seen at
    seen_at      TEXT NOT NULL,
    PRIMARY KEY (subject_kind, subject_id, reviewer, repo_id, path)
) WITHOUT ROWID;
CREATE INDEX idx_review_seen_repo ON review_seen(repo_id);
CREATE INDEX idx_review_seen_project ON review_seen(project_id);

-- An inline comment, anchored to lines of a snapshot or commit of the shadow repo.
CREATE TABLE review_comments (
    id           TEXT PRIMARY KEY,
    sid          TEXT NOT NULL UNIQUE,             -- rc…
    subject_kind TEXT NOT NULL CHECK (subject_kind IN ('issue', 'task')),
    subject_id   TEXT NOT NULL,
    project_id   TEXT NOT NULL DEFAULT '',
    repo_id      TEXT NOT NULL,
    repo         TEXT NOT NULL,
    path         TEXT NOT NULL,
    side         TEXT NOT NULL CHECK (side IN ('old', 'new', 'file')),
    line_start   INTEGER NOT NULL DEFAULT 0,
    line_end     INTEGER NOT NULL DEFAULT 0,
    commit_sha   TEXT NOT NULL,                    -- the commit of its side
    to_sha       TEXT NOT NULL,                    -- the diff's end when it was written
    author       TEXT NOT NULL DEFAULT '',
    body         TEXT NOT NULL,
    status       TEXT NOT NULL CHECK (status IN ('open', 'sent', 'resolved', 'outdated')),
    sent_round   INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL,
    updated_at   TEXT NOT NULL
);
CREATE INDEX idx_review_comments_subject ON review_comments(subject_kind, subject_id, status);
CREATE INDEX idx_review_comments_repo ON review_comments(repo_id);
CREATE INDEX idx_review_comments_project ON review_comments(project_id);
