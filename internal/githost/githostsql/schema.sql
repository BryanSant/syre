-- The git host's table (internal/githost; docs/design/githost.md). Applied beside the
-- base schema and edited in place like it. The repo (its name, projects and default
-- branch) is the legacy core's, named here by id only: no foreign key or join reaches
-- outside this file. A deleted repo removes its row through events.RepoDeleted (and its
-- bare repository moves to <git dir>/deleted).

-- One bare repository the hub hosts. dir is relative to the git directory
-- ("<project sid>/<repo sid>.git", fixed when it is created); project_id is the project
-- it was created in. refs_json is every ref as last recorded ({"refs/heads/main": sha}):
-- a push is the difference between it and the refs on disk.
CREATE TABLE hosted_repos (
    repo_id    TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    dir        TEXT NOT NULL UNIQUE,
    refs_json  TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- A person's public key for git over SSH (Settings → Devices). public_key is
-- "<type> <base64>"; fingerprint its OpenSSH SHA256 fingerprint, which is how a client
-- presenting it is found. Machines sign in with their fleet identity (the base
-- schema's transfer_keys, read through the hub), not with a row here.
CREATE TABLE git_ssh_keys (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    public_key   TEXT NOT NULL,
    fingerprint  TEXT NOT NULL UNIQUE,
    added_by     TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    last_used_at TEXT
);

-- A hosted repo's mirror on one machine (named by id: the fleet is the legacy core's).
-- sync_id, bundle (a blob digest, '' for none), wanted_json and head are the sync last
-- asked for; synced_json the refs the mirror last confirmed (its bundles are
-- incremental against them). Deleting the hosted repo deletes its mirror row.
CREATE TABLE hosted_repo_mirrors (
    repo_id      TEXT PRIMARY KEY REFERENCES hosted_repos(repo_id) ON DELETE CASCADE,
    machine_id   TEXT NOT NULL,
    state        TEXT NOT NULL CHECK (state IN ('pending', 'synced', 'failed')),
    sync_id      TEXT NOT NULL DEFAULT '',
    bundle       TEXT NOT NULL DEFAULT '',
    wanted_json  TEXT NOT NULL DEFAULT '{}',
    head         TEXT NOT NULL DEFAULT '',
    synced_json  TEXT NOT NULL DEFAULT '{}',
    path         TEXT NOT NULL DEFAULT '',
    error        TEXT NOT NULL DEFAULT '',
    requested_at TEXT,
    synced_at    TEXT,
    updated_at   TEXT NOT NULL
);
