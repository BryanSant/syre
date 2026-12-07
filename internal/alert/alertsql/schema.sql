-- The alert domain's tables (internal/alert; docs/design/alerts.md). Applied beside the
-- base schema and edited in place like it. Projects and environments are other domains'
-- rows, named here by id only: no foreign key or join reaches outside this file.

-- An alerting system a project's alerts are polled from. kind: alertmanager | datadog |
-- grafana; environment_id '' when every route names one; routes_json the routes (label
-- matchers → environment and service); sealed its credentials (one JSON value sealed with
-- the hub's secret key, bound to the id; '' none); the latest poll's outcome: last_poll_at,
-- last_ok_at, last_error, firing and unmapped (alerts that fire, mapped or not), failures
-- in a row and backoff_until while it fails.
CREATE TABLE alert_sources (
    id             TEXT PRIMARY KEY,
    sid            TEXT NOT NULL UNIQUE, -- al…
    project_id     TEXT NOT NULL,
    environment_id TEXT NOT NULL DEFAULT '',
    name           TEXT NOT NULL,
    kind           TEXT NOT NULL,
    url            TEXT NOT NULL,
    username       TEXT NOT NULL DEFAULT '',
    sealed         TEXT NOT NULL DEFAULT '',
    interval_ms    INTEGER NOT NULL,
    routes_json    TEXT NOT NULL DEFAULT '[]',
    enabled        INTEGER NOT NULL DEFAULT 1,
    last_poll_at   TEXT,
    last_ok_at     TEXT,
    last_error     TEXT NOT NULL DEFAULT '',
    firing         INTEGER NOT NULL DEFAULT 0,
    unmapped       INTEGER NOT NULL DEFAULT 0,
    failures       INTEGER NOT NULL DEFAULT 0,
    backoff_until  TEXT,
    created_by     TEXT NOT NULL DEFAULT '',
    created_at     TEXT NOT NULL,
    updated_at     TEXT NOT NULL
);
CREATE INDEX idx_alert_sources_project ON alert_sources(project_id);

-- An alert a source reported firing to the incident domain, kept until it stops: key is
-- the source's own identity of it; where it was mapped (environment, service), its labels
-- (the incident's signature), and the incident it reported to.
CREATE TABLE alert_firing (
    source_id      TEXT NOT NULL REFERENCES alert_sources(id) ON DELETE CASCADE,
    key            TEXT NOT NULL,
    environment_id TEXT NOT NULL,
    service        TEXT NOT NULL,
    labels_json    TEXT NOT NULL,
    detail         TEXT NOT NULL DEFAULT '',
    incident_id    TEXT NOT NULL DEFAULT '',
    since          TEXT NOT NULL,
    last_seen      TEXT NOT NULL,
    PRIMARY KEY (source_id, key)
);
