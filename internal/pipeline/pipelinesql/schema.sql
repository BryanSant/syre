-- The pipeline domain's tables (internal/pipeline; docs/design/factory.md, "Pipeline
-- runs" and "Blobs and artifacts"). Applied beside the base schema and edited in place
-- like it. Other domains' rows (projects, repos, machines, tasks) are named by id only:
-- no foreign keys or joins reach outside this file. A deleted repo or project removes
-- its runs through its events (events.RepoDeleted, events.ProjectDeleted).

-- One run of a repo's pipeline at one commit on one machine. state: queued | running |
-- passed | failed | canceled | error | skipped. requires_json is the union of the
-- steps' requires (fleet.Requires) the run is placed by; refusals counts machines that
-- refused it for them. digest_json is the run's protocol.RunDigest. trigger_key makes
-- queuing idempotent ("merge:<event id>"; '' for none).
CREATE TABLE pipeline_runs (
    id           TEXT PRIMARY KEY,
    sid          TEXT NOT NULL UNIQUE, -- pl…
    project_id   TEXT NOT NULL,
    repo_id      TEXT NOT NULL,
    ref          TEXT NOT NULL DEFAULT '',
    sha          TEXT NOT NULL DEFAULT '',
    triggered_by TEXT NOT NULL,            -- merge | manual
    trigger_key  TEXT NOT NULL DEFAULT '',
    task_id      TEXT NOT NULL DEFAULT '', -- the delivered task of a merge
    worker_id    TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL,
    error        TEXT NOT NULL DEFAULT '',
    requires_json TEXT NOT NULL DEFAULT '{}',
    refusals     INTEGER NOT NULL DEFAULT 0,
    digest_json  TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    started_at   TEXT,
    finished_at  TEXT,
    updated_at   TEXT NOT NULL
);
CREATE INDEX idx_pipeline_runs_repo ON pipeline_runs(repo_id, created_at);
CREATE INDEX idx_pipeline_runs_project ON pipeline_runs(project_id, created_at);
CREATE INDEX idx_pipeline_runs_state ON pipeline_runs(state, created_at);
CREATE UNIQUE INDEX idx_pipeline_runs_key ON pipeline_runs(trigger_key) WHERE trigger_key != '';

-- A run's steps in run order. state: pending | running | passed | failed | skipped.
-- output_tail is the end of the step's redacted output (at most 4 KiB).
CREATE TABLE pipeline_steps (
    run_id      TEXT NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
    idx         INTEGER NOT NULL,
    name        TEXT NOT NULL,
    run         TEXT NOT NULL DEFAULT '',
    release     INTEGER NOT NULL DEFAULT 0,
    state       TEXT NOT NULL,
    exit_code   INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    started_at  TEXT,
    finished_at TEXT,
    output_tail TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, idx)
) WITHOUT ROWID;

-- Artifacts: the files a passed run's steps declared, each a blob in the hub's blob
-- store named by digest ("sha256:<hex>"). name is the file's base name, unique within a
-- run (a deploy file names an artifact by it); path its repo path; step the step that
-- declared it. Recorded with the run's end; retention keeps each repo's last passed
-- runs' artifacts and those another domain still needs.
CREATE TABLE artifacts (
    id         TEXT PRIMARY KEY,
    run_id     TEXT NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL,
    repo_id    TEXT NOT NULL,
    sha        TEXT NOT NULL,
    step       TEXT NOT NULL,
    name       TEXT NOT NULL,
    path       TEXT NOT NULL,
    digest     TEXT NOT NULL,
    size       INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (run_id, name)
);
CREATE INDEX idx_artifacts_repo_sha ON artifacts(repo_id, sha, name);
CREATE INDEX idx_artifacts_digest ON artifacts(digest);

-- Images: the container images a passed run built ([[image]]), recorded with the run's
-- end like its artifacts. digest is the root manifest's (manifest_size its bytes),
-- blobs_json every other digest it reaches (a JSON array), all in the hub's blob store;
-- size the bytes of all of them;
-- reference where the hub's registry keeps it (<project key>/<name>:<commit>). name is
-- unique within a run (a deploy file's compose service names an image by it). Retention
-- keeps them like artifacts.
CREATE TABLE pipeline_images (
    id         TEXT PRIMARY KEY,
    run_id     TEXT NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL,
    repo_id    TEXT NOT NULL,
    sha        TEXT NOT NULL,
    name       TEXT NOT NULL,
    digest     TEXT NOT NULL,
    media_type TEXT NOT NULL,
    manifest_size INTEGER NOT NULL,
    size       INTEGER NOT NULL,
    platform   TEXT NOT NULL DEFAULT '',
    reference  TEXT NOT NULL,
    blobs_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    UNIQUE (run_id, name)
);
CREATE INDEX idx_pipeline_images_repo_sha ON pipeline_images(repo_id, sha, name);
