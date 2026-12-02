-- Projects Backbone Phase 2 (tk-526nm / epic tk-yce7g):
--   1. Decouple repos from single-owner project_id into a fleet-wide repo registry with
--      UNIQUE(remote_url) where remote_url != ''.
--   2. Add project_repos M:N join table (project_id, repo_id, created_at) with index on repo_id.
--   3. Migrate all existing repos into project_repos, deduplicating identical normalized
--      remote_urls across projects and remapping ticket_repo_bindings and tasks.repo_id cleanly.

CREATE TEMP TABLE tmp_repo_dedup (
    old_id       TEXT PRIMARY KEY,
    canonical_id TEXT NOT NULL DEFAULT '',
    project_id   TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    norm_url     TEXT NOT NULL DEFAULT ''
);

INSERT INTO tmp_repo_dedup (old_id, project_id, created_at, norm_url)
SELECT id, project_id, created_at, RTRIM(TRIM(remote_url), '/')
FROM repos;

UPDATE tmp_repo_dedup
SET norm_url = RTRIM(SUBSTR(norm_url, 1, LENGTH(norm_url) - 4), '/')
WHERE LOWER(norm_url) LIKE '%.git' AND LENGTH(norm_url) > 4;

UPDATE tmp_repo_dedup
SET norm_url = SUBSTR(norm_url, INSTR(norm_url, '://') + 3)
WHERE INSTR(norm_url, '://') > 0
  AND LOWER(SUBSTR(norm_url, 1, INSTR(norm_url, '://') - 1)) IN ('https', 'http', 'ssh', 'git');

UPDATE tmp_repo_dedup
SET norm_url = SUBSTR(norm_url, INSTR(norm_url, '@') + 1)
WHERE INSTR(norm_url, '@') > 0
  AND (INSTR(norm_url, '/') = 0 OR INSTR(norm_url, '@') < INSTR(norm_url, '/'));

UPDATE tmp_repo_dedup
SET norm_url = CASE
    WHEN INSTR(norm_url, ':22/') > 0 AND (INSTR(norm_url, '/') = 0 OR INSTR(norm_url, ':22/') < INSTR(norm_url, '/'))
    THEN SUBSTR(norm_url, 1, INSTR(norm_url, ':22/') - 1) || '/' || LTRIM(SUBSTR(norm_url, INSTR(norm_url, ':22/') + 4), '/')
    WHEN INSTR(norm_url, ':443/') > 0 AND (INSTR(norm_url, '/') = 0 OR INSTR(norm_url, ':443/') < INSTR(norm_url, '/'))
    THEN SUBSTR(norm_url, 1, INSTR(norm_url, ':443/') - 1) || '/' || LTRIM(SUBSTR(norm_url, INSTR(norm_url, ':443/') + 5), '/')
    WHEN INSTR(norm_url, ':80/') > 0 AND (INSTR(norm_url, '/') = 0 OR INSTR(norm_url, ':80/') < INSTR(norm_url, '/'))
    THEN SUBSTR(norm_url, 1, INSTR(norm_url, ':80/') - 1) || '/' || LTRIM(SUBSTR(norm_url, INSTR(norm_url, ':80/') + 4), '/')
    WHEN INSTR(norm_url, ':') > 1 AND (INSTR(norm_url, '/') = 0 OR INSTR(norm_url, ':') < INSTR(norm_url, '/')) AND SUBSTR(norm_url, 2, 1) != ':'
    THEN SUBSTR(norm_url, 1, INSTR(norm_url, ':') - 1) || '/' || LTRIM(SUBSTR(norm_url, INSTR(norm_url, ':') + 1), '/')
    ELSE norm_url
END
WHERE INSTR(norm_url, ':') > 0;

UPDATE tmp_repo_dedup
SET norm_url = CASE
    WHEN INSTR(norm_url, '/') > 1 THEN LOWER(SUBSTR(norm_url, 1, INSTR(norm_url, '/') - 1)) || SUBSTR(norm_url, INSTR(norm_url, '/'))
    ELSE LOWER(norm_url)
END
WHERE norm_url != '';

UPDATE tmp_repo_dedup
SET canonical_id = (
    SELECT r2.old_id
    FROM tmp_repo_dedup r2
    WHERE (tmp_repo_dedup.norm_url = '' AND r2.old_id = tmp_repo_dedup.old_id)
       OR (tmp_repo_dedup.norm_url != '' AND r2.norm_url = tmp_repo_dedup.norm_url)
    ORDER BY r2.created_at ASC, r2.old_id ASC
    LIMIT 1
);

-- Preserve ticket_repo_bindings with deduplicated repo_ids before rebuilding repos.
CREATE TEMP TABLE tmp_ticket_repo_bindings (
    ticket_id     TEXT NOT NULL,
    repo_id       TEXT NOT NULL,
    base_branch   TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (ticket_id, repo_id)
) WITHOUT ROWID;

INSERT OR IGNORE INTO tmp_ticket_repo_bindings (ticket_id, repo_id, base_branch, target_branch)
SELECT
    b.ticket_id,
    COALESCE(d.canonical_id, b.repo_id),
    b.base_branch,
    b.target_branch
FROM ticket_repo_bindings b
LEFT JOIN tmp_repo_dedup d ON d.old_id = b.repo_id;

-- Remap tasks.repo_id for any deduplicated repo rows.
UPDATE tasks
SET repo_id = (SELECT d.canonical_id FROM tmp_repo_dedup d WHERE d.old_id = tasks.repo_id)
WHERE repo_id IN (SELECT old_id FROM tmp_repo_dedup WHERE old_id != canonical_id);

-- Drop ticket_repo_bindings temporarily so repos can be rebuilt cleanly with foreign_keys=ON.
DROP TABLE ticket_repo_bindings;

-- Rebuild repos as a fleet-wide registry (no single-owner project_id FK).
CREATE TABLE repos_new (
    id             TEXT PRIMARY KEY,
    sid            TEXT NOT NULL UNIQUE,
    name           TEXT NOT NULL,
    remote_url     TEXT NOT NULL,
    default_branch TEXT NOT NULL DEFAULT '',
    verify_cmd     TEXT NOT NULL DEFAULT '',
    delivery_mode  TEXT NOT NULL DEFAULT '',
    merge_style    TEXT NOT NULL DEFAULT '',
    created_at     TEXT NOT NULL
);

INSERT INTO repos_new (id, sid, name, remote_url, default_branch, verify_cmd, delivery_mode, merge_style, created_at)
SELECT id, sid, name, remote_url, default_branch, verify_cmd, delivery_mode, merge_style, created_at
FROM repos
WHERE id IN (SELECT DISTINCT canonical_id FROM tmp_repo_dedup);

DROP TABLE repos;
ALTER TABLE repos_new RENAME TO repos;
CREATE UNIQUE INDEX idx_repos_remote_url ON repos(remote_url) WHERE remote_url != '';

-- Many-to-many join table linking projects and repos.
CREATE TABLE project_repos (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_id    TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_project_repos_repo ON project_repos(repo_id);

INSERT OR IGNORE INTO project_repos (project_id, repo_id, created_at)
SELECT project_id, canonical_id, created_at
FROM tmp_repo_dedup
WHERE project_id IN (SELECT id FROM projects);

-- Restore ticket_repo_bindings referencing the rebuilt repos table.
CREATE TABLE ticket_repo_bindings (
    ticket_id     TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    repo_id       TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    base_branch   TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (ticket_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_ticket_repo_bindings_repo ON ticket_repo_bindings(repo_id);

INSERT OR IGNORE INTO ticket_repo_bindings (ticket_id, repo_id, base_branch, target_branch)
SELECT ticket_id, repo_id, base_branch, target_branch
FROM tmp_ticket_repo_bindings;

DROP TABLE tmp_ticket_repo_bindings;
DROP TABLE tmp_repo_dedup;
