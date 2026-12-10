-- The maintenance domain's tables (internal/maintenance; docs/design/maintenance.md).
-- Applied beside the base schema and edited in place like it. Other domains' rows
-- (projects, machines, issues) are named by id only: no foreign keys or joins reach
-- outside this file. A deleted project removes its rows through its event.

-- A maintenance check run every interval. kind: disk | tls | backup | updates | drift;
-- machine_id '' runs it on the hub; subject is what it checks (a path, an address, a
-- directory or repo, an environment and repo), so a project has one schedule per kind,
-- machine and subject; params_json its kind's parameters and thresholds
-- (maintenance.Params). next_due_at moves in the transaction that starts a run. State:
-- verdict (ok | warn | fail | error, '' before the first result) and summary of the
-- latest result; tripped_at (NULL while not tripped), level (the worst verdict since),
-- count (results since), trips (in all), responded (the latest trip whose issue was dealt
-- with); issue_id/issue_ref its issue; decision ('' | capped). version counts writes of
-- the row: every UPDATE adds one, and a tick starts or defers a run only over the version
-- it read (next_due_at is no version: an edit can set it back to what a tick read).
CREATE TABLE maintenance_schedules (
    id          TEXT PRIMARY KEY,
    sid         TEXT NOT NULL UNIQUE, -- sc…
    project_id  TEXT NOT NULL,
    kind        TEXT NOT NULL,
    machine_id  TEXT NOT NULL DEFAULT '',
    subject     TEXT NOT NULL DEFAULT '',
    params_json TEXT NOT NULL DEFAULT '{}',
    interval_ms INTEGER NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    next_due_at TEXT NOT NULL,
    verdict     TEXT NOT NULL DEFAULT '',
    summary     TEXT NOT NULL DEFAULT '',
    last_run_at TEXT,
    tripped_at  TEXT,
    level       TEXT NOT NULL DEFAULT '',
    count       INTEGER NOT NULL DEFAULT 0,
    trips       INTEGER NOT NULL DEFAULT 0,
    responded   INTEGER NOT NULL DEFAULT 0,
    issue_id    TEXT NOT NULL DEFAULT '',
    issue_ref   TEXT NOT NULL DEFAULT '',
    decision    TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    version     INTEGER NOT NULL DEFAULT 0,
    UNIQUE (project_id, kind, machine_id, subject)
);
CREATE INDEX idx_maintenance_schedules_due ON maintenance_schedules(enabled, next_due_at);

-- One run of a schedule. state: pending (asked; a machine's answer outstanding) | done;
-- verdict and summary as judged; measure_json what was measured
-- (protocol.MaintenanceMeasure); error why nothing was.
CREATE TABLE maintenance_results (
    id           TEXT PRIMARY KEY,
    schedule_id  TEXT NOT NULL REFERENCES maintenance_schedules(id) ON DELETE CASCADE,
    project_id   TEXT NOT NULL,
    kind         TEXT NOT NULL,
    machine_id   TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL,
    verdict      TEXT NOT NULL DEFAULT '',
    summary      TEXT NOT NULL DEFAULT '',
    measure_json TEXT NOT NULL DEFAULT '{}',
    error        TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    observed_at  TEXT,
    finished_at  TEXT
);
CREATE INDEX idx_maintenance_results_schedule ON maintenance_results(schedule_id, created_at);
CREATE INDEX idx_maintenance_results_pending ON maintenance_results(state, machine_id);
