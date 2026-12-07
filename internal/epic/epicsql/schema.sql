-- The epic consolidator's tables (internal/epic; docs/design/epic-consolidator.md).
-- Epics, issues, projects, repos and machines are other domains' and named by id only: no
-- foreign keys or joins to their tables. Nothing compacts them; a project's or a repo's
-- deletion forgets its rows.

-- An epic's integration branch (syre/epic/<epic sid>) in one repo's shadow repo.
CREATE TABLE epic_branches (
    epic_id    TEXT NOT NULL,
    epic_sid   TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    repo_id    TEXT NOT NULL,
    repo       TEXT NOT NULL,
    name       TEXT NOT NULL,
    base_sha   TEXT NOT NULL,            -- the default branch's commit it is based on
    tip_sha    TEXT NOT NULL DEFAULT '', -- where it is
    updated_at TEXT NOT NULL,
    PRIMARY KEY (epic_id, repo_id)
);
CREATE INDEX idx_epic_branches_project ON epic_branches(project_id);
CREATE INDEX idx_epic_branches_repo ON epic_branches(repo_id);

-- One child's work of one repo going into the integration branch.
CREATE TABLE epic_merges (
    id         TEXT PRIMARY KEY,
    epic_id    TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    issue_id   TEXT NOT NULL,
    issue_sid  TEXT NOT NULL,
    repo_id    TEXT NOT NULL,
    repo       TEXT NOT NULL,
    state      TEXT NOT NULL CHECK (state IN ('pending', 'merged', 'conflict', 'resolved', 'failed')),
    head_sha   TEXT NOT NULL DEFAULT '', -- the child's work merged
    commit_sha TEXT NOT NULL DEFAULT '', -- the integration branch's tip after it
    files_json TEXT NOT NULL DEFAULT '[]', -- a conflict's files
    resolution TEXT NOT NULL DEFAULT '', -- the issue resolving a conflict
    error      TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (epic_id, issue_id, repo_id)
);
CREATE INDEX idx_epic_merges_project ON epic_merges(project_id);
CREATE INDEX idx_epic_merges_repo ON epic_merges(repo_id);

-- A new head of a repo's default branch going into an epic's integration branch.
CREATE TABLE epic_syncs (
    id         TEXT PRIMARY KEY,
    epic_id    TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    repo_id    TEXT NOT NULL,
    repo       TEXT NOT NULL,
    branch     TEXT NOT NULL,            -- the default branch
    head_sha   TEXT NOT NULL,            -- its new head
    state      TEXT NOT NULL CHECK (state IN ('pending', 'merged', 'conflict', 'resolved', 'failed', 'superseded')),
    commit_sha TEXT NOT NULL DEFAULT '', -- the integration branch's tip after it
    files_json TEXT NOT NULL DEFAULT '[]', -- a conflict's files
    resolution TEXT NOT NULL DEFAULT '', -- the issue resolving a conflict
    error      TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (epic_id, repo_id, head_sha)
);
CREATE INDEX idx_epic_syncs_project ON epic_syncs(project_id);
CREATE INDEX idx_epic_syncs_repo ON epic_syncs(repo_id);

-- An epic's final gate (the integration branch's) and its one delivery task.
CREATE TABLE epic_finals (
    epic_id     TEXT PRIMARY KEY,
    project_id  TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL CHECK (state IN ('', 'gating', 'gate_failed', 'review')),
    machine_id  TEXT NOT NULL DEFAULT '',
    task_id     TEXT NOT NULL DEFAULT '',
    failed_step TEXT NOT NULL DEFAULT '',
    output      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    updated_at  TEXT NOT NULL
);
CREATE INDEX idx_epic_finals_project ON epic_finals(project_id);
