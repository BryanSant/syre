-- The deploy domain's tables (internal/deploy; docs/design/factory.md, "Deploys").
-- Applied beside the base schema and edited in place like it. Other domains' rows
-- (projects, repos, machines, pipeline runs) are named by id only: no foreign keys or
-- joins reach outside this file. A deleted project or repo removes its rows through its
-- events (events.ProjectDeleted, events.RepoDeleted).

-- A named place a project runs. kind: staging | production. requires_approval: a deploy
-- here waits for a person's Approve. position orders promotion (lowest first). deployer:
-- syred (the targets' syred applies a deploy) | gitops (the hub commits it to the
-- manifests repo gitops_json names: a deploy.GitOps; '' for syred).
CREATE TABLE environments (
    id                TEXT PRIMARY KEY,
    sid               TEXT NOT NULL UNIQUE, -- en…
    project_id        TEXT NOT NULL,
    name              TEXT NOT NULL,
    kind              TEXT NOT NULL,
    requires_approval INTEGER NOT NULL,
    position          INTEGER NOT NULL,
    deployer          TEXT NOT NULL,
    gitops_json       TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL,
    UNIQUE (project_id, name)
);

-- The machines a deploy to an environment is applied to.
CREATE TABLE environment_targets (
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    machine_id     TEXT NOT NULL,
    created_at     TEXT NOT NULL,
    PRIMARY KEY (environment_id, machine_id)
) WITHOUT ROWID;
CREATE INDEX idx_environment_targets_machine ON environment_targets(machine_id);

-- An environment's named secret set. sealed is the values (a JSON object of key →
-- value), sealed with the hub's secret key and bound to the set's id; keys_json lists the
-- keys so the API can show them without opening the values.
CREATE TABLE secret_sets (
    id             TEXT PRIMARY KEY,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name           TEXT NOT NULL,
    keys_json      TEXT NOT NULL DEFAULT '[]',
    sealed         TEXT NOT NULL,
    updated_at     TEXT NOT NULL,
    UNIQUE (environment_id, name)
);

-- A repo's latest run on its default branch in a project that passed or failed, as
-- pipeline.RunFinished told it: what the next release is built from. deploy_file is the
-- repo's .syre/deploy.toml at that commit ('' none); compose_json the compose files its
-- compose services name, read from the commit too (a JSON object: repo path → text);
-- problem says why it cannot be released. external is the commit's external CI as the
-- release gate last read it ('' when the repo's gate does not ask; none | pending |
-- passed | failed | unknown), with its summary, the check's URL and a failed job's digest.
CREATE TABLE deploy_heads (
    project_id  TEXT NOT NULL,
    repo_id     TEXT NOT NULL,
    repo        TEXT NOT NULL,
    run_id      TEXT NOT NULL,
    run_sid     TEXT NOT NULL,
    sha         TEXT NOT NULL,
    passed      INTEGER NOT NULL,
    deploy_file TEXT NOT NULL DEFAULT '',
    compose_json TEXT NOT NULL DEFAULT '{}',
    problem     TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL,
    external         TEXT NOT NULL DEFAULT '',
    external_summary TEXT NOT NULL DEFAULT '',
    external_url     TEXT NOT NULL DEFAULT '',
    external_digest  TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_deploy_heads_repo ON deploy_heads(repo_id);

-- What a repo's head needs besides a passed pipeline run to be released in a project:
-- external_checks, its commit's external CI passed too.
CREATE TABLE release_gates (
    project_id      TEXT NOT NULL,
    repo_id         TEXT NOT NULL,
    external_checks INTEGER NOT NULL,
    updated_by      TEXT NOT NULL DEFAULT '',
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (project_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_release_gates_repo ON release_gates(repo_id);

-- A project's services pinned to commits and artifact (or image) digests. repos_json is
-- []deploy.ReleaseRepo; services_json []protocol.DeployService (never secret values);
-- content_key hashes both, so the same content is not released twice.
CREATE TABLE releases (
    id            TEXT PRIMARY KEY,
    sid           TEXT NOT NULL UNIQUE, -- rl…
    project_id    TEXT NOT NULL,
    content_key   TEXT NOT NULL,
    repos_json    TEXT NOT NULL,
    services_json TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    UNIQUE (project_id, content_key)
);
CREATE INDEX idx_releases_project ON releases(project_id, created_at);

-- One release applied to one environment. state: awaiting_approval | queued | applying |
-- health_check | succeeded | failed | rolled_back | canceled. triggered_by: release |
-- promote | rollback. request_key makes asking idempotent ('' for none).
-- previous_release_id is the release the environment ran when the deploy started.
-- gitops_json is what a gitops environment's deploy did in its manifests repo (a
-- deploy.GitOpsApply; '' none).
CREATE TABLE deploys (
    id                  TEXT PRIMARY KEY,
    sid                 TEXT NOT NULL UNIQUE, -- dp…
    project_id          TEXT NOT NULL,
    release_id          TEXT NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
    environment_id      TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    state               TEXT NOT NULL,
    triggered_by        TEXT NOT NULL,
    request_key         TEXT NOT NULL DEFAULT '',
    requester           TEXT NOT NULL DEFAULT '',
    approver            TEXT NOT NULL DEFAULT '',
    previous_release_id TEXT NOT NULL DEFAULT '',
    error               TEXT NOT NULL DEFAULT '',
    gitops_json         TEXT NOT NULL DEFAULT '',
    created_at          TEXT NOT NULL,
    approved_at         TEXT,
    started_at          TEXT,
    finished_at         TEXT,
    updated_at          TEXT NOT NULL
);
CREATE INDEX idx_deploys_environment ON deploys(environment_id, created_at);
CREATE INDEX idx_deploys_project ON deploys(project_id, created_at);
CREATE INDEX idx_deploys_state ON deploys(state, created_at);
CREATE UNIQUE INDEX idx_deploys_key ON deploys(request_key) WHERE request_key != '';

-- A person's decision on a deploy that waited for approval (docs/design/factory.md,
-- "Decision timing"): available_at is when the deploy was asked for, decided_at when the
-- person approved or denied it. verdict: approved | denied. Not a foreign key to deploys:
-- the decision outlives its deploy's retention; a project's go with the project.
CREATE TABLE deploy_decisions (
    deploy_id        TEXT PRIMARY KEY,
    project_id       TEXT NOT NULL,
    environment_id   TEXT NOT NULL,
    environment_kind TEXT NOT NULL,
    verdict          TEXT NOT NULL,
    person           TEXT NOT NULL,
    available_at     TEXT NOT NULL,
    decided_at       TEXT NOT NULL
);
CREATE INDEX idx_deploy_decisions_time ON deploy_decisions(decided_at);
CREATE INDEX idx_deploy_decisions_project ON deploy_decisions(project_id, decided_at);

-- A deploy on one machine. state: queued | applying | health_check | a final deploy
-- state. health: the gate's verdict. rollback_asked: the hub asked a succeeded target to return
-- to its previous release (another target failed). log_tail: the failing service's
-- redacted output (at most 4 KiB).
CREATE TABLE deploy_targets (
    deploy_id   TEXT NOT NULL REFERENCES deploys(id) ON DELETE CASCADE,
    machine_id  TEXT NOT NULL,
    state       TEXT NOT NULL,
    health      TEXT NOT NULL DEFAULT '',
    rolled_back INTEGER NOT NULL DEFAULT 0,
    rollback_asked INTEGER NOT NULL DEFAULT 0,
    note        TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    log_tail    TEXT NOT NULL DEFAULT '',
    started_at  TEXT,
    finished_at TEXT,
    PRIMARY KEY (deploy_id, machine_id)
) WITHOUT ROWID;
CREATE INDEX idx_deploy_targets_machine ON deploy_targets(machine_id, state);
CREATE INDEX idx_deploy_targets_state ON deploy_targets(state);
