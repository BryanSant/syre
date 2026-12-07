# Scheduled maintenance: deterministic checks with thresholds (design)

Status: built (F7 part b). Linked from [factory.md](factory.md) and [modules.md](modules.md).

A host taken from bare to serving by a runbook ([runbooks.md](runbooks.md)) still needs
looking after: its disk fills, its certificate nears expiry, the hub's backups stop,
security updates pile up, someone changes what the runbook set up. **Scheduled
maintenance** is a hub table of checks, each a deterministic measurement with warn and
fail thresholds, run on an interval by **hub timers**. A check that crosses a threshold
files an issue. No model watches a clock, and no agent touches a host: the hub measures
or asks syred to, judges the number, and files the issue (the factory's decisions 3 and
"deterministic over prompted").

## The checks

The kinds are a closed set (`protocol.MaintenanceKind`), each with typed parameters and
thresholds (`maintenance.Params`: exactly the field of the schedule's kind is set). A
threshold left 0 takes its default when the schedule is saved, so a stored schedule says
every number it judges by.

| Kind | Runs on | Measures | Parameters (defaults) | Verdict |
|---|---|---|---|---|
| `disk` | a machine or the hub | the filesystem holding `path`: size and space free to unprivileged users (statfs; `GetDiskFreeSpaceEx` on Windows) | `path` (the root on Linux and macOS, the system drive on Windows; the hub's data directory on the hub), `warn_percent` 85, `fail_percent` 95 (used), `warn_free_gib`, `fail_free_gib` (off at 0) | warn/fail when used ≥ the percent **or** free < the GiB |
| `tls` | the hub or a machine (probed from there) | the certificate chain a TLS server presents at `address` (an https URL or host[:port], port 443 by default; `server_name` for SNI): the earliest expiry in the chain | `warn_days` 21, `fail_days` 7 | warn/fail with fewer days left; an expired certificate always fails. Trust is not judged (a self-signed or internal certificate is measured too): clients report that |
| `backup` | the hub | `dir`: the newest `syre backup` archive there (`syre-backup-<UTC time>.tar.gz`, by the time in its name); or `repo`: how long a hosted repo's mirror ([githost.md](githost.md#mirrors)) has lagged the hub | exactly one of `dir` (absolute, on the hub) and `repo`; `warn_hours` 26, `fail_hours` 50 | warn/fail at that age; a directory without an archive fails; a mirror in sync is ok however long ago it last needed to sync |
| `updates` | a Linux machine | the security updates its package manager has pending, from what it last fetched (never refreshed: no root, no network): `apt-check` (Ubuntu), else a simulated `apt-get -s upgrade` (Debian: `Inst` lines from a `-security` origin), else `dnf -C updateinfo list --security` (Fedora, RHEL; dnf 4 and 5 output) | `warn_count` 1, `fail_count` 20 | warn/fail at that many |
| `drift` | a Linux machine | the checks of the runbook last applied with success to `environment` from `repo`, run again on the machine (privileged ones through `sudo -n`, like an apply); nothing is applied, no script is sent | `repo`, `environment` | fail when any step that is for the host no longer holds |

A measurement that cannot be made (the path does not exist, the server does not answer,
no apt or dnf, a drift check whose runbook was never applied there, privileged checks
without passwordless sudo) is verdict **`error`**: shown on the schedule, and it neither
trips nor recovers it. An unreachable machine or endpoint is the fleet's or the incident
checks' business; a check that cannot measure says so and waits.

The set is deliberately small. Each kind answers "is this host or the hub drifting
toward an outage that no deploy will cause": a full disk, an expired certificate, lost
backups, unpatched packages, a host that no longer looks like what its runbook made.
Service health is the deploy checks' job ([factory.md](factory.md#checks-and-incidents)).

## Schedules and the hub timers

A **schedule** (table `maintenance_schedules`, sid `sc…`) is one check in a project:
its kind, where it runs (`machine_id`, `""` the hub), its parameters, its **interval**
and whether it is enabled. A project has one schedule per kind, machine and **subject**
(the path, address, directory or repo, environment and repo): a second is refused
(409).

**An interval, not cron.** The quantities checked change over hours and days; when
exactly in the hour a disk is measured does not matter, and an interval has no time
zone, no syntax to get wrong and an obvious catch-up rule. An interval is a Go duration
or whole days (`"90m"`, `"6h"`, `"7d"`), between one minute and 30 days; the defaults
are 1 hour (disk, backup), 6 hours (drift) and 12 hours (tls, updates).

**The timers** (`maintenance.Service.Run`): a loop that ticks at start, every 15 s, and
whenever a schedule is made due (created, Run now). A tick (`Tick`) starts every enabled
schedule whose `next_due_at` has passed:

- **Once, however late.** The next run is the first time after now on the schedule's
  phase (`NextDue`: due plus whole intervals). A hub that slept, or was down, through
  five intervals runs each schedule once on waking and keeps its phase: an hourly check
  due at 09:00, ticked at 14:30, runs once and next at 15:00.
- **Restart-safe.** `next_due_at` is in the database and moves in the transaction that
  inserts the run (`StartRun`, a compare-and-set on the old due time). A restart neither
  loses a run (what came due while the hub was down runs at the first tick) nor repeats
  one, and two ticks at once (a restart racing a tick) start it once.
- **One outstanding run per schedule.** A check of a machine is a `maintenance.check`
  sent through `fleet.Dispatcher`; a machine that is away gets it when it links and
  caught up (the Dispatcher's `Current`), and is sent it again on every link until it
  answers (a syred that restarted mid-check lost it). While a run is outstanding, a due
  tick moves the schedule on and sends that run again instead of asking twice. The
  hub's own checks (its disk, a TLS probe from the hub, its backups and mirrors) are
  measured in the tick, each bounded to two minutes.

A check is not *work* in the placement sense: it holds no slot, waits for no admission
and is not refused by directives or the machine policy. It only reads, for seconds, and
a serving production host is exactly what needs measuring.

## On the machine

syred's side is `internal/worker/maintenance` (registered with the daemon's handler
registry). It measures what `maintenance.check` names with `internal/maintenance/probe`
(the measurements both sides share; the hub uses the same code for what it measures
itself) and answers `maintenance.result`, **spooled** (final status), so a measurement
taken while the hub sleeps arrives when it wakes. A drift check runs
`wrunbook.Recheck`: the runbook applier's runner (`Local`: privileged checks through
`sudo -n`, never a password), checks only, in a private directory under
`<state>/maintenance`. syred never judges: the thresholds are the hub's, so changing one
needs no new syred.

| Message | Direction | Payload |
|---|---|---|
| `maintenance.check` | hub → syred | run id, kind, the kind's probe: `disk {path}`, `tls {address, server_name}`, `drift {repo, sha, digest, environment, steps}` (updates: none) |
| `maintenance.result` | syred → hub, spooled (final status) | run id, kind, the measure (`disk {path, total_bytes, free_bytes}`, `tls {address, subject, issuer, not_after}`, `updates {security, total, source}`, `drift {repo, sha, digest, environment, steps}`), or why there is none (`error`), when it was observed |

A result for a run that is not outstanding on the machine that sends it (answered
already, the schedule deleted, moved to another machine) changes nothing. A schedule
moved to another machine while a run was outstanding ends that run in error at its next
tick and asks the new machine afresh. A schedule of a machine that was removed from the
fleet keeps its one outstanding run until a person moves or deletes it.

## Verdicts, trips and the issue

The hub judges each result against the schedule's thresholds at the time it was
measured: `ok`, `warn`, `fail` or `error`, with a summary that says the number and the
thresholds (`/srv 97.0% used, 3.0 GiB free; warn at 85%, fail at 95%`). Each result is a
row of `maintenance_results` with its measure.

- **Trip.** A `warn` or `fail` after a result that was neither (or the first) trips the
  schedule: `tripped_at`, its level, its count (1) and its trip number, with
  `maintenance.CheckTripped` in the same transaction.
- **Repeat.** Another `warn` or `fail` while tripped bumps the count and **nothing
  else**: no issue, no note, no event (deduplicated like incidents).
- **Escalation.** `fail` after the trip was a `warn` raises the level and publishes
  `CheckTripped` again (escalated): its issue gets a note.
- **Recovery.** `ok` while tripped clears the trip with `maintenance.CheckRecovered`:
  its issue gets a note and is **never closed by Syre**. One ok result recovers it: the
  quantities checked do not flap like a health probe, and an interval of hours is its own
  debounce.

**The issue** (the domain's own subscriber to `CheckTripped`, idempotent per trip: the
issue is found again by a marker line naming the schedule and the trip):

- **One open issue per schedule**, which is per check and target. A trip whose schedule
  has an issue still open notes it ("tripped again"); a trip after a person finished or
  canceled the last one files a new one (the last one was dealt with; this trip is
  news).
- It is a **chore** labelled `maintenance`, priority P1 for a fail and P2 for a warn, in
  the project's **backlog**, not ready for Autopilot: no agent gets a shell on a host, so
  whether the fix is a runbook change an agent can author (enable unattended upgrades,
  prune old releases) or a person's hands is the Orchestrator's or a person's call. Its
  body has the measurement against the thresholds, since when, the schedule and its
  interval, what usually answers that kind, and the schedule's **recent results** (the
  last ten: time, verdict, summary).
- A project holds at most `max_open_issues` (5 by default) open maintenance issues:
  beyond that the trip is recorded without one (decision `capped`) and a person may file
  it (`POST /api/maintenance/{id}/file`).

The response publishes `maintenance.CheckResponded` (filed, noted, or capped), which is
the pulse trigger `maintenance_tripped`: `maintenance check failed: disk /srv on vps
(sc7k2m3p): /srv 97.0% used, 3.0 GiB free; warn at 85%, fail at 95%; filed I7QK3M`
(`warns:` for a warn).

**Why its own domain and not the incident domain.** Asked whether Syre Cloud would run
them as separate services: yes. An incident is a deployed service's check in an
environment, keyed by release, rolled back inside a deploy's watch window and guarded
against auto-fix loops; every part of that is about deploys. A maintenance check has no
release, no environment (a disk is a machine's), nothing to roll back and no fix
Autopilot runs. What they share is the issue tracker, and that is a consumer interface
each declares (`maintenance.IssueFiler`, `incident.IssueFiler`) and the composition root
satisfies over the same legacy-core issues (`coreMaintenanceIssues` and `coreIssues`
share `fileSystemIssue`, `commentAsSyre`, `openLabelledIssues`). The runbook domain is
separate too: it decides what to apply and who approves it; maintenance only reads, on a
clock, and asks the runbook domain for the revision a drift check runs
(`runbook.Service.LastApplied`).

## Configuration

Schedules, their thresholds and intervals are the hub's data, edited over REST (and the
web app); `hub.toml` holds only what is hub-wide:

```toml
[maintenance]
max_open_issues = 5   # per project; beyond it trips wait for a person
```

Per-kind defaults are in code (above), filled into a schedule when it is saved, so a
schedule never changes meaning because a default did.

## REST

Every route is a person's (`hubapi.Person`): what runs on machines and where is a
person's decision, and MCP credentials get 403 (`TestMaintenanceRefusesMCPCredentials`).
Bodies are read strictly: an unknown member (a misspelt threshold) is refused rather than
dropping a check.

| Route | |
|---|---|
| `GET /api/maintenance?project=&verdict=` | schedules (`ScheduleView`), oldest first |
| `POST /api/maintenance` `{project, kind, machine?, interval?, enabled?, <kind>: {…}}` | make one (201); it runs at once, then every interval |
| `GET /api/maintenance/{id}` | one schedule with its last 20 results |
| `PATCH /api/maintenance/{id}` `{machine?, interval?, enabled?, <kind>?: {…}}` | change it (the kind's object replaces its parameters) |
| `DELETE /api/maintenance/{id}` | delete it and its results; its issue stays |
| `POST /api/maintenance/{id}/run` | run it now (202) |
| `POST /api/maintenance/{id}/file` | file a capped trip's issue, whatever the cap |
| `GET /api/maintenance/{id}/results?limit=` | its results, newest first (50, at most 500) |

`machine` is a machine's id, sid or name, or `""`/`"hub"` for the hub. Browsers get
`fleet.update` kind `maintenance` with `{schedule: ScheduleView}` on every change and
`{deleted: <id>}`.

**The Orchestrator** has no maintenance action or `inspect` kind: the MCP schema budget
(2,500 tokens) has no room for one, and nothing in maintenance is the Orchestrator's to
run or decide. It hears of a trip from the pulse and reads the issue like any other.
(This phase trimmed redundant parameter descriptions instead: the schema is at 2,465.)

## Retention

Each schedule keeps its newest 100 finished results (about four days at an hourly
check) and any outstanding one; older results go in the compaction pass (step
`maintenance`, after `incidents`). Schedules are a person's and stay until deleted;
a deleted project takes its schedules and results (`maintenance.forget-deleted-project`).
Settings → Storage line "Maintenance".

## The domain

`internal/maintenance` (the Service: schedules, `Tick`/`Run`, judging, the responses;
consumer interfaces `Projects`, `Machines`, `IssueFiler`, `Runbooks`, `Mirrors`,
`Updates`), `internal/maintenance/probe` (the measurements, shared with syred),
`maintenancesql` (`maintenance.sql`: `maintenance_schedules`, `maintenance_results`),
`maintenancehttp`; syred's `internal/worker/maintenance`; `internal/protocol/maintenance.go`.
Events: `maintenance.tripped`, `maintenance.responded`, `maintenance.recovered`.
Subscribers: `maintenance.respond-tripped`, `maintenance.note-recovered`,
`maintenance.forget-deleted-project`, `pulse.maintenance-tripped`.

## Deliberately not done

- Cron expressions and time-of-day windows (an interval is enough; see above).
- Acting on a trip: no automatic `syre backup`, package upgrade, cleanup or runbook
  re-apply. A drift trip's fix is applying the runbook again, which is a person's (or the
  Orchestrator's `apply_runbook`) request through the runbook domain's approvals.
- Judging certificate trust, OCSP, or a certificate's names; checks of machines other
  than Linux for `updates` and `drift`; package managers other than apt and dnf.
- Scheduling `syre backup` itself: the backup check tells you it stopped; cron or a
  systemd timer runs it.
- An MCP surface (above).

The web app (`web/src/features/maintenance`): Settings → Maintenance makes, changes and
deletes a project's checks (a kind picker, where it runs as the kind allows, the interval as
written, and the kind's fields with the hub's defaults as placeholders; the form checks what
the hub checks, and shows the hub's refusal as it says it). Ship lists each project's checks
with their verdict (grey before the first run), summary, last and next run, the trip and its
issue, File issue for a capped trip, Run now, and the recent results (a drift result's steps
as chips). `/sc…` opens Ship on the check. Live through `fleet.update` kind `maintenance`.
