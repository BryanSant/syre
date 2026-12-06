-- The incident domain's tables (internal/incident; docs/design/factory.md, "Checks and
-- incidents"). Applied beside the base schema and edited in place like it. Other
-- domains' rows (projects, environments, repos, releases, deploys, issues, machines) are
-- named by id only: no foreign keys or joins reach outside this file. A deleted project
-- removes its incidents through events.ProjectDeleted.

-- A deduplicated failing check of a deployed service. fingerprint hashes (project,
-- environment, service, kind, signature). state: open | resolved. kind: health | unit |
-- log. decision: '' | capped | loop_guard (what waits for a person). responded is the
-- latest opening (opens) whose rollback and issue are done.
CREATE TABLE incidents (
    id              TEXT PRIMARY KEY,
    sid             TEXT NOT NULL UNIQUE, -- nc…
    fingerprint     TEXT NOT NULL UNIQUE,
    project_id      TEXT NOT NULL,
    environment_id  TEXT NOT NULL,
    environment     TEXT NOT NULL,
    service         TEXT NOT NULL,
    repo_id         TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL,
    signature       TEXT NOT NULL DEFAULT '',
    state           TEXT NOT NULL,
    count           INTEGER NOT NULL,
    opens           INTEGER NOT NULL,
    detail          TEXT NOT NULL DEFAULT '',
    log_tail        TEXT NOT NULL DEFAULT '',
    interval_ms     INTEGER NOT NULL DEFAULT 0,
    flapping        INTEGER NOT NULL DEFAULT 0,
    release_id      TEXT NOT NULL DEFAULT '',
    release_sid     TEXT NOT NULL DEFAULT '',
    machine_id      TEXT NOT NULL DEFAULT '',
    issue_id        TEXT NOT NULL DEFAULT '',
    issue_ref       TEXT NOT NULL DEFAULT '',
    decision        TEXT NOT NULL DEFAULT '',
    rolled_back_id  TEXT NOT NULL DEFAULT '',
    rolled_back_sid TEXT NOT NULL DEFAULT '',
    rollback_id     TEXT NOT NULL DEFAULT '',
    rollback_sid    TEXT NOT NULL DEFAULT '',
    responded       INTEGER NOT NULL DEFAULT 0,
    first_seen      TEXT NOT NULL,
    last_seen       TEXT NOT NULL,
    opened_at       TEXT NOT NULL,
    green_since     TEXT,
    resolved_at     TEXT,
    updated_at      TEXT NOT NULL
);
CREATE INDEX idx_incidents_project ON incidents(project_id, state, opened_at);
CREATE INDEX idx_incidents_state ON incidents(state, opened_at);
CREATE INDEX idx_incidents_issue ON incidents(issue_id) WHERE issue_id != '';

-- How each machine last reported an incident's check. state: ok | failing.
CREATE TABLE incident_machines (
    incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
    machine_id  TEXT NOT NULL,
    state       TEXT NOT NULL,
    at          TEXT NOT NULL,
    PRIMARY KEY (incident_id, machine_id)
) WITHOUT ROWID;

-- What happened to an incident, in order (its latest 200 entries). kind: opened |
-- reopened | rolled_back | no_rollback | filed | capped | commented | issue_reopened |
-- held | fix_landed | resolved.
CREATE TABLE incident_timeline (
    incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL,
    at          TEXT NOT NULL,
    kind        TEXT NOT NULL,
    note        TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (incident_id, seq)
) WITHOUT ROWID;

-- A merge that delivered an incident's issue: the commit that claims to fix it ('' when
-- the forge did not say which).
CREATE TABLE incident_fixes (
    incident_id TEXT NOT NULL REFERENCES incidents(id) ON DELETE CASCADE,
    repo_id     TEXT NOT NULL,
    sha         TEXT NOT NULL,
    landed_at   TEXT NOT NULL,
    PRIMARY KEY (incident_id, repo_id, sha)
) WITHOUT ROWID;
