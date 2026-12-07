# Data retention (SYR-CSCWP)

Syre keeps what people come back for and drops the bulk. Live and recent work keeps
every detail; older finished work is summarised rather than deleted; time series are
rolled up. The hub enforces this itself, in small steps, and shows it in
**Settings → Storage** (database size, a breakdown by kind, the blob store's size, the
policy in plain words, editable periods and **Compact now**).

## Policy per table

| Table | Policy |
| --- | --- |
| `tasks`, `chat_sessions` | Kept until the user deletes them (deleting a project, chat or task cascades to its history). |
| `chat_messages` (API-key orchestrator transcripts) | Kept with the chat. |
| `chat_events` (agent chat stream, also the agent chat transcript) | Turns that ended more than **30 days** ago (`retention_detail_days`) keep only the transcript kinds (`store.ChatEventKeepKinds`: `user_message`, `syre_note`, `message`, `session_ready`, `turn_end`, `error`, `elicitation`, `elicitation_resolved`). Tool calls, reasoning, plans, usage, rate limits, sub-agent activity and status events are dropped. |
| `task_events` | Tasks that finished more than **30 days** ago keep only milestones (`store.TaskEventKeepKinds`: `milestone`, `summary`, `exit`, `error`, `waiting_input`, `control`, `steer`, `review`, `delivery`, `command`, `syre_worktree`, `git_worktree`). Tool calls, file edits, usage, quota and other telemetry are dropped. |
| `fleet_events` (fleet timeline) | Everything for **90 days** (`retention_fleet_days`), then only human actions and failures (`store.FleetEventKeepSQL`: actor `user`, vetoes, `to_status = failed`) until **365 days** (`retention_fleet_summary_days`), then deleted. |
| `usage_events` | Per call for **30 days** (`retention_usage_days`), then folded into `usage_daily`. |
| `usage_daily` | Daily totals per provider, model and account, kept **365 days** (`retention_usage_daily_days`). Usage views read both tables. |
| `machine_vitals`, `machine_vitals_rollup` | Raw 15-second samples 12 hours, hourly roll-ups 30 days, daily roll-ups 365 days (SYR-WY5F2, `RollupVitals`). |
| `metric_samples` | Per-session and agent/other load (SYR-PEEBE): 1-minute rows **2 days** (`retention_metrics_minute_days`, 1–14), hourly roll-ups **30 days** (`retention_metrics_hourly_days`, 7–365: at least the timeline's 1-week range). Rolled up and pruned hourly with the vitals (`RollupMetrics`). Tasks keep their peaks (`tasks.peak_rss_mb`, `peak_cpu_pct`). |
| `audit_log` | 90 days, at most 100,000 rows (`AuditRetention`, pruned inline). |
| `artifacts` (a passed pipeline run's files, [factory.md](factory.md#blobs-and-artifacts)) | Each repo keeps the artifacts of its **last 10 passed runs** (`retention_artifact_runs`, 1–1000), whatever their age, and every artifact whose digest a pinned `blob.Referrer` names (the deploy domain: what a live release pins). Other artifact rows are deleted. |
| `pipeline_images` (a passed run's container images, [factory.md](factory.md#images)) | Kept exactly like artifacts (the same N runs, and every image whose digest a live release pins). Each image row that goes deletes its tag in the hub's registry (`<project>/<name>:<commit>`), only while the tag still names that image; the registry forgets the untagged manifest a day later. |
| `pipeline_runs`, `pipeline_steps` | Queued and running runs are never touched. Each repo's last N passed runs (the same N) are kept; other ended runs that still hold an artifact or an image are kept with it; the rest are deleted with their steps **90 days** after they ended (`retention_pipeline_days`, 7–3650). |
| Registry (`registry_*` tables, [registry.md](registry.md#garbage-collection)) | Every manifest a tag reaches, the images an index lists and the manifests that refer to a kept one (referrers); an untagged manifest a day after it was pushed goes. A blob a repository holds is kept while a manifest of it names it, else a day after it was linked. Uploads with no request for a day, and empty repositories after a day, go. |
| Blob store (`<home>/blobs`, or a bucket: [blobs.md](blobs.md); outside the database) | The blob collector's mark and sweep (`blob.Service.Collect`, the one path that deletes blobs): a blob no `blob.Referrer` names (the pipeline domain's artifact and image rows; through `Pins`, live releases, pending mirror bundles and everything the registry still records) is deleted once it is a day old (a bucket's: by its object's modification time) and was not kept (`Keep`: told to a machine or client, or about to be named) in the last day. In a bucket each pass also aborts multipart uploads a stopped hub left unfinished for over an hour. |
| `releases`, `deploys`, `deploy_targets` ([factory.md](factory.md#retention-of-releases-deploys-and-incidents)) | What is live is kept (each project's latest release, each environment's current and previous release and the deploys that say so, deploys that have not ended and the releases they apply or return to); besides that each project keeps its **last 20 releases** and each environment its **last 50 deploys**. A release goes with its deploys, a deploy with its targets. `deploy_decisions` are kept (the decision timing). |
| `incidents` and their timelines, machines and fixes | Every open incident; each project's **last 50 resolved** ones (by when they resolved). |
| `maintenance_results` ([maintenance.md](maintenance.md#retention)) | Each schedule's **last 100** finished results and any outstanding one. Schedules are a person's and are kept. |
| `turn_snapshots`, `snapshot_chats`, `snapshot_forks` ([snapshots.md](snapshots.md#retention)) | Never compacted with `chat_events`. A chat's rows (and its turns' refs in the hub's shadow repos) go with the chat, its repo or its project; an issue's chats' rows go **90 days after the issue's work landed** (`snapshot.Config.DeliveredFor`); a chat without an issue keeps them until it is deleted. The shadow repos are gc'd after the step reaps refs there. |
| `provenance_merges`, `provenance_hunks`, `provenance_repo_settings` ([provenance.md](provenance.md#retention)) | Never compacted: who wrote each delivered line outlives the turn snapshots and chat events it was computed from. They go with their repo or project. The `provenance` step deletes nothing: it records merges still pending after a day from what the hub has. |
| `review_decisions` | Kept, like reviews: a row per Review decision ([factory.md](factory.md#decision-timing)). |
| `devices`, `pairing_codes`, `machine_join_codes` | Expired codes and revoked devices pruned after a day (`PruneAuth`, join-code creation). |
| Everything else (questions, holds, requests, overrides, vetoes, reviews, settings, memory) | Small; kept until the related work or machine is deleted. |

Periods (and the number of passed runs that keep their artifacts) are edited in
Settings → Storage within sane bounds (`store.RetentionBounds`; summaries never shorter
than the detail they summarise) and stored in `settings`.

## What is never compacted

- Anything belonging to a task that is not finished (`completed`, `failed`, `canceled`).
  A task that runs again loses its `compacted_at` and is compacted again later.
- Chats that are busy (`starting`, `working`, `awaiting_decision`) or suspended, held, or waiting
  on an open question or user request.
- **Pinned work.** A Keep toggle (chat header, Work session strip, Plan review panel;
  `PUT /api/{tasks,chats}/{id}/keep`) sets `keep`; pinned tasks and chats, and their
  fleet timeline events, are never compacted.

## Markers and the UI

- `tasks.compacted_at`: when the task's verbose events were dropped. The review panel says
  so.
- `chat_sessions.compacted_at` / `compacted_before`: when retention last dropped detail
  and the age cutoff it used. The transcript shows "Detailed events (tool calls,
  reasoning, plans) from before *date* were compacted on *date*. The conversation itself
  is kept." instead of an error or an empty pane.
- `chat_sessions.compacted_seq` / `compact_next_at`: internal cursor. Retention walks a
  chat from `compacted_seq` and finds candidates by an index on `compact_next_at` (the
  oldest event it has not looked at), so it never rescans what it already compacted.

## How it runs

The hub runs a pass three minutes after start and then hourly (`retentionLoop`). A pass
walks the steps `tasks`, `chats`, `fleet`, `usage` (`store.CompactSteps`), then the
factory domains' `pipeline`, `deploys`, `incidents`, `maintenance`, `snapshots`, `provenance` and `registry`,
each in batches of at most 500 rows, one short transaction per batch (`CompactHistory`),
and sleeps 20 ms between batches so other writers get the hub's single SQLite connection.
A periodic pass stops after 1,000 batches; the next pass continues. Every batch is atomic
and the next one starts from what the database holds, so stopping anywhere (restart,
shutdown) is safe. The usage roll-up adds a batch to `usage_daily` and deletes it from
`usage_events` in the same transaction, so a call is never counted twice.

The base schema's steps are the store's (`store.CompactSteps`); the factory domains add
their own after them in the hub's composition root ([modules.md](modules.md)), each
batching over its own tables. The pipeline domain's `pipeline` step
(`pipeline.Service.Compact`) first drops the artifact rows that are not kept, then the
ended runs that are not kept and hold no artifact (their steps go with them). It keeps the
digests the root's `Pins` name (the `blob.Referrer`s other domains add: the deploy
domain's live releases, factory.md "Deploys"). If one fails, the step is skipped this pass, and so is the blob
sweep: nothing an unanswered Referrer might need is deleted. The deploy domain's `deploys`
step (`deploy.Service.Compact`) and the incident domain's `incidents` step
(`incident.Service.Compact`), like the maintenance domain's `maintenance` step
(`maintenance.Service.Compact`), delete by count, not age (see the table); a release they
delete stops pinning its artifacts, which the next pass's `pipeline` step may then drop.

The registry's `registry` step (`registry.Service.Compact`) forgets what is not live (see
the table) right before the collector, so its blobs go in the same pass.

When the database steps completed, the `blobs` step (`blob.Service.Collect`) marks every
digest a Referrer names, walks the blob store and deletes the unmarked blobs (see the
table), recording how many and the bytes freed (`freed_blob_bytes`); Settings → Storage
shows its last run (`blob_gc`: when, digests in use, blobs deleted, bytes freed).

Then it returns free pages to the file system with `PRAGMA incremental_vacuum` in steps
of 1,024 pages (databases are created with `auto_vacuum = INCREMENTAL`) and truncates the
WAL. **Compact now** runs an unbounded pass in the background; its progress is at
`GET /api/storage/compact` and it is audit-logged (`storage.compact`; retention changes
are `storage.retention`).

The storage breakdown uses SQLite's `dbstat` (exact page usage, cached five minutes;
`?fresh=1` re-measures), or row counts times typical row sizes when the SQLite build
lacks it.

The breakdown follows what compaction does rather than table names:

- **Conversations**: `chat_messages` (orchestrator transcripts) plus the `chat_events` of
  the transcript kinds compaction keeps (`store.ChatEventKeepKinds`). Agent-chat
  conversations live in `chat_events`, so counting only `chat_messages` would make them
  look tiny.
- **Session detail**: every other `chat_events` row (tool calls with their output,
  reasoning, plans, usage, status and other streamed events): the part compaction drops.
- **Pipeline runs**: `pipeline_runs`, `pipeline_steps` (with their output tails) and the
  `artifacts` rows. The artifacts' bytes are in the blob store, shown apart (its blob
  count and bytes, measured by walking it, cached with the breakdown).

`dbstat` measures pages per table, not per kind, so the `chat_events` space is split
between the two in proportion to `SUM(length(json))` of each kind group (one grouped
scan, done with the cached measurement); row counts are exact.

## Scale

A synthetic database of 2,000 finished agent chats dated 60 days ago (12 turns each, six
tool calls with ~1.4 KB of output per turn: 360,000 events, 415 MB) compacts to 36 MB:
288,000 rows dropped in 584 batches, 95 vacuum steps; about 2 s of database work (plus
the 20 ms yields when the hub paces it), and the longest single write transaction was
19 ms (a vacuum step). Run it with
`SYRE_RETENTION_SCALE_DIR=/var/tmp go test ./internal/store/sqlite -run TestRetentionScale -v`.
