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
