-- Projects Backbone Phase 3 (tk-2j937 / epic tk-yce7g):
-- Persist dismissed/ignored discovered repositories so they are never re-prompted.

CREATE TABLE ignored_repos (
    key        TEXT PRIMARY KEY,
    remote_url TEXT NOT NULL DEFAULT '',
    path       TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
