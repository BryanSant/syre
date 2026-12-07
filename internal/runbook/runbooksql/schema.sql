-- The runbook domain's tables (internal/runbook; docs/design/runbooks.md). Applied beside
-- the base schema and edited in place like it. Other domains' rows (projects, repos,
-- environments, machines, pipeline runs) are named by id only: no foreign keys or joins
-- reach outside this file. A deleted project or repo removes its rows through its events.

-- A repo's .syre/host.toml at a commit of its default branch whose run passed (or had no
-- pipeline), as pipeline.RunFinished carried it. digest pins the runbook: its file and
-- every script. scripts_json: [{path, digest, size, content}]; steps_json the parsed steps
-- (protocol.RunbookStep); problem says why it cannot be applied.
CREATE TABLE runbook_revisions (
    id           TEXT PRIMARY KEY,
    project_id   TEXT NOT NULL,
    repo_id      TEXT NOT NULL,
    repo         TEXT NOT NULL,
    sha          TEXT NOT NULL,
    run_id       TEXT NOT NULL,
    run_sid      TEXT NOT NULL,
    digest       TEXT NOT NULL,
    host_file    TEXT NOT NULL,
    scripts_json TEXT NOT NULL DEFAULT '[]',
    steps_json   TEXT NOT NULL DEFAULT '[]',
    privileged   INTEGER NOT NULL DEFAULT 0,
    problem      TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    UNIQUE (repo_id, sha)
);
CREATE INDEX idx_runbook_revisions_repo ON runbook_revisions(repo_id, created_at);
CREATE INDEX idx_runbook_revisions_project ON runbook_revisions(project_id);

-- A proof of a runbook (by digest) on a disposable guest of one OS image. state: queued |
-- running | passed | failed | error | unavailable. first_json, second_json: the two
-- passes' steps (protocol.RunbookStepReport).
CREATE TABLE runbook_proofs (
    id          TEXT PRIMARY KEY,
    sid         TEXT NOT NULL UNIQUE, -- gp…
    project_id  TEXT NOT NULL,
    repo_id     TEXT NOT NULL,
    revision_id TEXT NOT NULL REFERENCES runbook_revisions(id) ON DELETE CASCADE,
    digest      TEXT NOT NULL,
    image       TEXT NOT NULL,
    arch        TEXT NOT NULL,
    state       TEXT NOT NULL,
    machine_id  TEXT NOT NULL DEFAULT '',
    backend     TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    refusals    INTEGER NOT NULL DEFAULT 0,
    first_json  TEXT NOT NULL DEFAULT '[]',
    second_json TEXT NOT NULL DEFAULT '[]',
    created_at  TEXT NOT NULL,
    started_at  TEXT,
    finished_at TEXT
);
CREATE INDEX idx_runbook_proofs_digest ON runbook_proofs(digest, image, arch, created_at);
CREATE INDEX idx_runbook_proofs_state ON runbook_proofs(state);

-- A runbook revision applied to an environment's machines. state: proving |
-- awaiting_approval | queued | applying | succeeded | failed | canceled. reasons_json why
-- it waited for a person; key makes asking idempotent ('' none).
CREATE TABLE runbook_applications (
    id             TEXT PRIMARY KEY,
    sid            TEXT NOT NULL UNIQUE, -- ap…
    project_id     TEXT NOT NULL,
    repo_id        TEXT NOT NULL,
    revision_id    TEXT NOT NULL REFERENCES runbook_revisions(id) ON DELETE CASCADE,
    digest         TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    state          TEXT NOT NULL,
    reasons_json   TEXT NOT NULL DEFAULT '[]',
    requester      TEXT NOT NULL,
    approver       TEXT NOT NULL DEFAULT '',
    key            TEXT NOT NULL DEFAULT '',
    error          TEXT NOT NULL DEFAULT '',
    created_at     TEXT NOT NULL,
    approved_at    TEXT,
    started_at     TEXT,
    finished_at    TEXT,
    updated_at     TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_runbook_applications_key ON runbook_applications(key) WHERE key != '';
CREATE INDEX idx_runbook_applications_env ON runbook_applications(environment_id, repo_id, created_at);
CREATE INDEX idx_runbook_applications_project ON runbook_applications(project_id, created_at);

-- An application on one machine. state: waiting | queued | applying | planned | succeeded |
-- failed | canceled. image/arch: the OS its proof is of. steps_json:
-- protocol.RunbookStepReport. plan_json: the steps of its plan pass (a tofu step's plan in
-- each), what a person approved.
CREATE TABLE runbook_targets (
    application_id TEXT NOT NULL REFERENCES runbook_applications(id) ON DELETE CASCADE,
    machine_id     TEXT NOT NULL,
    image          TEXT NOT NULL DEFAULT '',
    arch           TEXT NOT NULL DEFAULT '',
    state          TEXT NOT NULL,
    steps_json     TEXT NOT NULL DEFAULT '[]',
    plan_json      TEXT NOT NULL DEFAULT '[]',
    error          TEXT NOT NULL DEFAULT '',
    started_at     TEXT,
    finished_at    TEXT,
    PRIMARY KEY (application_id, machine_id)
) WITHOUT ROWID;
CREATE INDEX idx_runbook_targets_machine ON runbook_targets(machine_id, state);

-- What a person approved: an environment may run a repo's runbook of exactly this digest
-- (its file and every script) with no new approval. scripts_json: [{path, digest, size}].
CREATE TABLE runbook_grants (
    environment_id TEXT NOT NULL,
    repo_id        TEXT NOT NULL,
    digest         TEXT NOT NULL,
    privileged     INTEGER NOT NULL,
    scripts_json   TEXT NOT NULL DEFAULT '[]',
    approver       TEXT NOT NULL,
    application_id TEXT NOT NULL,
    approved_at    TEXT NOT NULL,
    PRIMARY KEY (environment_id, repo_id, digest)
) WITHOUT ROWID;
