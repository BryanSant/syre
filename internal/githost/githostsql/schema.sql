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
