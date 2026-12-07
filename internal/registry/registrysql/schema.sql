-- The registry's tables (internal/registry; docs/design/registry.md). Applied beside the
-- base schema and edited in place like it. Projects are the legacy core's, named here by
-- id only: no foreign key or join reaches outside this file. The bytes of every layer,
-- config and manifest are blobs in the hub's blob store, named here by digest.

-- A repository: "<project key>/<path>" in names, a project's by id here. Pushing to a
-- repository of a project makes it.
CREATE TABLE registry_repos (
    id         TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    path       TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (project_id, path)
);

-- A blob a repository holds: uploaded to it or mounted into it. A pull of a blob reads
-- it only through its repository's link; deleting a blob of a repository deletes the
-- link (the bytes go when nothing names them). linked_at is renewed when a client asks
-- about an old link (it is about to name the blob in a manifest).
CREATE TABLE registry_blobs (
    repo_id   TEXT NOT NULL REFERENCES registry_repos(id) ON DELETE CASCADE,
    digest    TEXT NOT NULL,
    size      INTEGER NOT NULL,
    linked_at TEXT NOT NULL,
    PRIMARY KEY (repo_id, digest)
);

-- A manifest (image manifest, image index, Docker manifest or manifest list) of a
-- repository. artifact_type, subject and annotations_json are what the referrers API
-- lists.
CREATE TABLE registry_manifests (
    repo_id          TEXT NOT NULL REFERENCES registry_repos(id) ON DELETE CASCADE,
    digest           TEXT NOT NULL,
    media_type       TEXT NOT NULL,
    size             INTEGER NOT NULL,
    artifact_type    TEXT NOT NULL DEFAULT '',
    subject          TEXT NOT NULL DEFAULT '',
    annotations_json TEXT NOT NULL DEFAULT '{}',
    created_at       TEXT NOT NULL,
    PRIMARY KEY (repo_id, digest)
);
CREATE INDEX registry_manifests_subject ON registry_manifests(repo_id, subject) WHERE subject <> '';

-- What a manifest names: its config and layers (blob), an index's manifests (manifest).
-- Garbage collection walks these.
CREATE TABLE registry_manifest_refs (
    repo_id  TEXT NOT NULL,
    manifest TEXT NOT NULL,
    digest   TEXT NOT NULL,
    size     INTEGER NOT NULL,
    kind     TEXT NOT NULL CHECK (kind IN ('blob', 'manifest')),
    PRIMARY KEY (repo_id, manifest, digest, kind),
    FOREIGN KEY (repo_id, manifest) REFERENCES registry_manifests(repo_id, digest) ON DELETE CASCADE
);
CREATE INDEX registry_manifest_refs_digest ON registry_manifest_refs(repo_id, kind, digest);

-- A tag names one manifest of its repository; deleting the manifest deletes its tags.
CREATE TABLE registry_tags (
    repo_id    TEXT NOT NULL,
    tag        TEXT NOT NULL,
    digest     TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (repo_id, tag),
    FOREIGN KEY (repo_id, digest) REFERENCES registry_manifests(repo_id, digest) ON DELETE CASCADE
);

-- An upload in progress: its bytes are a file named id in the registry's upload
-- directory. One with no request for a day is dropped.
CREATE TABLE registry_uploads (
    id         TEXT PRIMARY KEY,
    repo_id    TEXT NOT NULL REFERENCES registry_repos(id) ON DELETE CASCADE,
    started_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- External registries (docs/design/registry.md, "External registries"). A registry's
-- credential, by host: kind ghcr | dockerhub | ecr | gar; what people may see of it in
-- the clear (user name, ECR's access key id and region, GAR's service account); sealed its
-- secrets (a token, a secret access key, a JSON key: one JSON value sealed with the hub's
-- secret key, bound to the host); from_environment: ECR's or GAR's secret is read from
-- the hub's environment when used. last_error and last_used_at are its latest use.
CREATE TABLE registry_credentials (
    host             TEXT PRIMARY KEY,
    kind             TEXT NOT NULL,
    username         TEXT NOT NULL DEFAULT '',
    access_key_id    TEXT NOT NULL DEFAULT '',
    region           TEXT NOT NULL DEFAULT '',
    client_email     TEXT NOT NULL DEFAULT '',
    from_environment INTEGER NOT NULL DEFAULT 0,
    sealed           TEXT NOT NULL DEFAULT '',
    last_error       TEXT NOT NULL DEFAULT '',
    last_used_at     TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);

-- A repository of an external registry ("ghcr.io/acme/api") a project's pipeline image
-- is pushed to after every passed run on its repo's default branch.
CREATE TABLE registry_push_targets (
    id         TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    image      TEXT NOT NULL,
    repository TEXT NOT NULL,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    UNIQUE (project_id, image, repository)
);

-- One push of a run's image to a target, tagged with its commit. state: queued | pushing
-- | pushed | failed; a failure is tried again at next_at, a few times.
CREATE TABLE registry_pushes (
    id          TEXT PRIMARY KEY,
    target_id   TEXT NOT NULL REFERENCES registry_push_targets(id) ON DELETE CASCADE,
    project_id  TEXT NOT NULL,
    run_id      TEXT NOT NULL,
    run_sid     TEXT NOT NULL DEFAULT '',
    image       TEXT NOT NULL,
    commit_sha  TEXT NOT NULL,
    digest      TEXT NOT NULL,
    media_type  TEXT NOT NULL,
    size        INTEGER NOT NULL,
    destination TEXT NOT NULL,
    state       TEXT NOT NULL,
    attempts    INTEGER NOT NULL DEFAULT 0,
    next_at     TEXT NOT NULL,
    error       TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    finished_at TEXT,
    UNIQUE (target_id, run_id)
);
CREATE INDEX registry_pushes_due ON registry_pushes(state, next_at);
