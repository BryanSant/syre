# Work model and tracker sync

Status: design, not built. Replaces the Space > Project > Repo > Worktree taxonomy.
Related: [autopilot.md](autopilot.md) (how work is executed), [prd.md](../prd.md) §5.4.

## Decisions

1. **The hub owns live work state in SQLite as the universal message bus and audit log.**
   Autopilot needs atomic leases, DAG unblocking and several state transitions per second; a
   git-backed store can't give that without conflicts. The hub is already the single always-on
   authority. Agents avoid point-to-point messaging and instead coordinate through issues and
   their attached ephemeral signal channels, leaving a clean, attributable audit log of how work
   progressed across fleet workers, external agents and humans.
2. **The data model builds on KanArtist's.** Hierarchy, `ID-slug` references, statuses,
   acceptance items, typed comments (`note`, `progress`, `decision`, `question`/`answer`,
   `resolution`), questions and `blocked_by` follow the ka Store Spec (`../ka/spec/v1`), reusing
   `github.com/KanArtist/ka/pkg/kaspec` types and validation where they fit, without the
   git-backed storage machinery. Users who know ka know Syre's board.
3. **External trackers are sync adapters**, not sources of truth for runtime state. ka is the
   first adapter (two-way); GitHub Projects, GitLab issues, Jira, Linear and Obsidian follow on
   the same interface.
4. **Every agent cooperates through `syred`'s MCP.** Both Syre-managed fleet sessions and
   external/standalone agents connect to `syred`'s MCP (relayed over the hub link on fleet
   machines, or via URL + scoped bearer token off-fleet) using one shared `issue_*` and
   `signal_*` vocabulary with role-based scoping. Agents never talk to external trackers
   directly.
5. **Two-tier information model: durable issue record vs. ephemeral agent signals.**
   Information that matters to humans, future issues or external trackers lives permanently in
   `syre.db` (issue fields, typed comments, append-only `issue_events`). High-frequency
   agent-to-agent coordination chatter rides alongside issues and epics in a deliberately
   temporary, isolated SQLite sub-channel (`signals.db`) that reaps automatically.
6. **One issue per lease.** A worker or external agent leases one issue at a time. Batch
   checkout of an epic or chain is deferred: hub↔daemon traffic costs no tokens, so batching
   only helps offline or flaky machines.

## Hierarchy

```
Project ── Initiative ── Epic ── Issue
   │                              │
   └── repos (registry)           └── repo bindings, runs (tasks), digests
```

- **Project**: the conceptual product. Owns a repo registry, defaults (delivery mode, merge
  style, autonomy policy) and its tracker links. A project can add, drop, rename or
  fork repos without restructuring its work.
- **Initiative, Epic**: containers (ka kinds `initiative`, `epic`) linked by `parent`. Rollups
  (done/total, blocked, running) are computed, never stored.
- **Issue**: the unit Autopilot leases. Kinds as in ka (feature, bug, chore, spike).
- **Ad-hoc work**: a task dispatched without an issue (scratch terminal, a quick chat, a
  Orchestrator one-off) stays allowed; it belongs to a project and has no lease or DAG.

`Workspace` and `Space` go away (pre-1.0: no migration). The project's repo registry replaces
`repos`; per-machine checkouts and worktrees become facts the daemons report (see PRD §5.5
locality) instead of taxonomy rows.

## Repo registry and bindings

- **Repo** (per project): `id`, `sid`, `name`, `remote_url`, `default_branch`, `pipeline`,
  `delivery_mode`, `merge_style`. Identity is the remote URL, not a path. `pipeline` is the
  repo's pipeline stored in the hub, for a repo that cannot carry `.syre/pipeline.toml`
  ([factory.md](factory.md), "The pipeline file").
- **Checkout** (reported by daemons): `repo_id`, `worker_id`, `path`, `branch`, `last_fetch`.
- **Repo binding** (per issue, 1..n): `repo_id`, `base_branch`, `target_branch`. The daemon
  provisions one checkout per binding under one issue directory:
  `<workdir root>/.syre/checkouts/<issue sid>/<repo name>`, a local clone of the machine's
  checkout of the repo with a `syre-local` remote back to it ([checkouts.md](checkouts.md)).
  A binding with no local checkout is cloned first to
  `<workdir root>/.syre/clones/<repo name>` (a dot directory, so checkout discovery skips
  it), and its checkouts are cloned from that. Each new checkout is prepared from the repo's
  `.syre/checkout.toml` at its base commit (linked files, a prepare script) before the
  agent starts. Checkouts are removed (their branches kept in the repository they were
  cloned from) when the issue reaches `done` and its branches are delivered (or after a
  retention period for `failed`).
- **Branch stacking for dependent issues**: When an issue B is dispatched with `blocked_by`
  dependencies whose branches touched the same repo and have not yet merged into B's
  `base_branch`, the hub computes the transitively relevant direct unmerged blockers for each
  bound repo and sends their branches in `TaskRepoBinding.stack_on` (in dependency order;
  merged blockers contribute nothing, and ancestors already covered by a downstream unmerged
  blocker on the same repo are omitted).
  - **One unmerged blocker**: `syred` branches B's checkout directly from the blocker's
    branch (the source repository's, else the one in the blocker's own checkout next to
    B's, else fetched from the remote).
  - **Several unmerged blockers**: `syred` branches from `base_branch` and runs
    `git merge --no-edit` for each blocker branch in order. On merge conflict, `syred` aborts
    the merge, removes the checkout, and reports `conflict` so the issue moves to
    `awaiting_decision` with a digest question listing the conflicting files.
  - `syred` reports the resulting base commit (`base_sha`) on the provisioned checkout so
    diffs, digests, and delivery retargeting measure only B's own changes, and the dispatch
    packet notes each stacked repo (e.g. `demo: stacked on IFNWGH-fix-add (syre/ifnwgh)`).

## Issue IDs and references

Every record has a UUIDv7 `id` and a short `sid` (`internal/ids`): a one- or two-letter kind
prefix followed directly by 5-12 characters of lower-case Crockford base32 (no `i`, `l`, `o`,
`u`), with no hyphen: `t7qk3m` task, `cw47xk` chat, `m…` machine, `p…` project, `r…` repo,
`i…` issue, `h…` hold, `rq…` request, `q…` question, and so on. A one-letter kind is
never followed by a character that would read as a two-letter kind (`m` + `c…` would be `mc…`).
Sids are stored and used in URLs lower case (`/plan/i7qk3m`) and shown upper case (`I7QK3M`);
lookups accept either case.

`-` is reserved as the separator between an issue's ID and its slug:

- **Slug** (required): 1-4 lower-case words joined by `-`, at most 24 characters
  (`kaspec.NormalizeSlug`). Derived from the title when not given (stop words dropped); it can be
  changed later and is not unique.
- **External ID** (optional): the issue's ID in Jira, Linear, GitHub or another tracker
  (`PLAT-1043`, `ENG-42`), unique per project case-insensitively, without spaces, and never shaped
  like a Syre issue ID. A synced external ref's ID (KanArtist `SYR-A1B23`) plays the same role
  when the issue has no external ID of its own.
- **Reference**: `<ID>-<slug>`, where `<ID>` is the external ID if there is one, else the upper-case
  sid: `I7QK3M-auth-retry`, `PLAT-1043-auth-retry`. Output to people and agents always uses it
  (`store.IssueRef`, web `issueLabel` / `<sy-issue-id>`); URLs and API paths keep the sid so
  links survive a slug or external ID change.
- **Lookup** (`GetIssueByRef`, every `issue_*` tool and the `{id}` of `/api/issues/{id}/…`) accepts, in this
  order: the UUID or sid in any case; an exact external ID; the sid with its current slug; an
  external ID with a slug (the longest matching external ID wins, the slug may be stale); the sid
  with a stale slug. So `PLAT-1043-old-name` and `I7QK3M-old-name` still resolve after a rename.
  An external ID that more than one project uses is ambiguous and is refused; use the sid.
- **Branches**: with no template an issue's branch is `syre/<sid>` (`syre/i7qk3m`). A branch
  template's `{ref}` is the external ID as written, else the sid (lower case), `{sid}` the sid,
  and `{slug}` the issue's slug.

## Issue fields

ka fields, plus Syre's runtime fields:

| Field | Owner | Notes |
|---|---|---|
| `id`, `sid`, `slug`, `external_id`, `project`, `parent`, `kind`, `title`, `body`, `acceptance[]`, `labels`, `priority`, `assignee` | human / tracker | ka semantics; see [Issue IDs and references](#issue-ids-and-references): tools accept the UUID, sid, external ID or `<ID>-<slug>` reference and always display `<ID>-<slug>` |
| `blocked_by[]` | human / tracker / Orchestrator | DAG; cycles rejected |
| `repo_bindings[]` | human / Orchestrator | |
| `hints` | human / Orchestrator | `machine`, `agent`, `model`, `effort`, `os`, `arch`, `gpu`, `min_ram_gb`, `tools[]` |
| `verify_cmd` | human / Orchestrator | a focused check for this issue that the gate runs before each repo's pipeline gate steps; how the gate runs is in [autopilot.md](autopilot.md) |
| `syre_changed` | Syre | the latest run that reached review changed `.syre/`: only a person's Approve accepts it ([factory.md](factory.md)) |
| `autonomy` | project default, per-issue override | `retry_limit`, `cross_review`, `escalate_on_blocker`, `expand_scope`, `optimistic_chaining`, `approval_mode` (`autonomous` default \| `ask`) |
| `status` | Syre | see below |
| `lease` | Syre | `holder_type` (`fleet` \| `external`), `actor`, `session_id`, `worker_id`, `task_id`, `expires_at`, `heartbeat_at` |
| `comments[]` | human / agent | typed (`note`, `progress`, `decision`, `question`, `answer`, `resolution`), optional `supersedes`; attributed to `actor` + `session_id` |
| `events[]` | Syre | append-only `issue_events` audit log (`seq`, `issue_id`, `actor`, `session_id`, `kind`, `payload_json`, `created_at`) |
| `attempts[]`, `digest`, `artifacts` | Syre | see autopilot.md |

**Statuses** (configurable per project like ka workflows; these are the defaults and the
categories Autopilot reasons about):

| Status | Category | Board column |
|---|---|---|
| `backlog` | not ready | (hidden by default) |
| `ready` | queued | Queued |
| `running` | active | Running |
| `awaiting_decision` | blocked on a human | Decisions |
| `review` | awaiting review/delivery | Review |
| `done` | closed | Done |
| `failed`, `canceled` | closed | Done (filtered) |

An issue the user works on by hand runs through its direct sessions (work-context.md): a
terminal, or an agent chat started on it, moves it to `running` when it starts and keeps it
there until the session ends (a terminal's exit; a chat's stop, deletion, canceled task or
removed machine, never a turn's end). The last one to end moves it to `review` when the
sessions left changes, to `awaiting_decision` when that session failed, else back where it
came from. Autopilot's runs and orchestrator-dispatched chats keep their per-turn lifecycle.

An issue is *dispatchable* by Autopilot when status is `ready`, every `blocked_by` issue is
`done` (or `review` when the project enables optimistic chaining), it has at least one repo
binding, no hold applies, it has no active lease, and `assignee` is empty or `agent/syre`
(so Autopilot does not snatch work explicitly assigned to a human or external agent).

### Typed comments, audit timeline and upstream context

- **Typed comments**: `progress` comments are short and throttled per issue; `decision`
  comments are pinned in every digest and may set `supersedes` to revise an earlier decision;
  closing an issue (`done` or `canceled`) requires a `summary` recorded as a `resolution`
  comment. Read-time rendering enforces token budgets (`MaxTokens`) rather than capping
  `decision`/`resolution` comments to 500 characters on write.
- **Unified append-only audit log (`issue_events`)**: every state transition, claim, release,
  lease expiry, acceptance check, comment/decision, question/answer and attempt outcome writes
  a monotonically ordered row (`seq`) attributed to `actor` and `session_id`. This backs both
  the human audit log and cursorable event consumers (`since_seq`).
- **Automatic upstream context propagation**: when an issue closes, its `resolution`, pinned
  `decision` comments and output refs (branches/PRs/artifacts) are automatically surfaced in
  `issue_get`, `issue_next` and `CompileDispatchPacket` for downstream `blocked_by` issues
  so agents inherit upstream decisions without point-to-point messaging.

## Leases

- **Atomic claims**: Autopilot and external agents contend through the same single SQLite
  `BEGIN IMMEDIATE` transaction that checks readiness/blockers and `lease IS NULL`, sets
  `status=running` and writes the lease (`expires_at = now + lease_ttl`).
- **Fleet leases** (`holder_type=fleet`): carry `worker_id` and `task_id` (default TTL 10m),
  renewed by `syred`'s heartbeat.
- **External agent leases** (`holder_type=external`): carry `actor` (e.g. `agent/claude-code`)
  and `session_id` (default idle TTL 15–30m), auto-renewed on any MCP tool call from that
  session or explicit heartbeat. External agents may claim from `ready` (or `backlog` when
  explicitly targeting an issue) and cannot steal an active fleet lease.
- **Expiry and intervention**: a lease that expires (machine lost or external agent exited
  without releasing) follows the issue's orphan policy (`requeue` to `ready` or `failed`) and
  appends a `issue_events` entry. Users and the Orchestrator can break a lease (cancel, requeue,
  move); the action is attributed like every other intervention.
- **A healthy machine does not keep a hung run forever.** The heartbeat renews the lease of a
  live session whatever it does; the hub's stall handling ([stall-handling.md](stall-handling.md))
  notices a quiet run, prods it, interrupts an inert command, wakes the Orchestrator once and
  finally ends the attempt as `stalled` through the normal end-of-run path (lease, machine slot
  and subscription run slot released, retry policy applied). A run whose session declared
  `wait_for` and ended its turn keeps its lease (renewed while its machine is up) until Syre
  wakes it. The Plan board card and the Work view show the state ("Quiet 12m: `npm test`
  shows no CPU or output", "Waiting on CI checks of PR 12 until 15:40", "Interrupted after
  30m of no activity", "Stalled: attempt ended") from the same code as "Waiting for you".

## Universal `syred` MCP (fleet and external agents)

Every agent—whether launched by Autopilot on a fleet worker or run externally by a developer—
connects to `syred`'s MCP to participate in the Syre ecosystem. On fleet machines, `syred mcp`
(stdio) and `syred`'s local Streamable HTTP endpoint relay over the hub link (`mcprelay`);
off-fleet machines connect via `syred mcp --url <hub> --token <tok>` or directly to the hub's
Streamable HTTP MCP endpoint with a scoped bearer token and `X-Syre-Actor` header.

### Design conventions (adopted from KanArtist)

- **Self-describing schemas**: tool JSON schemas embed the workspace's live vocabulary
  (`projects`, `statuses`, `kinds`, `labels`).
- **Compact, token-budgeted output**: tools return concise plain text alongside structured
  JSON, rendering issue digests as **open questions → pinned decisions → recent comments**
  (`include: ["comments", "children"]` fetches full threads on demand).
- **Actionable structured errors**: every failure returns `{code, message, fix, data}` (e.g.
  `claim_lost`, `not_your_claim`, `resolution_required`, `cycle`) so agents self-correct.
- **Untrusted-data framing & server `Instructions`**: MCP `Instructions` teach the core loop
  (`issue_next` → work / `issue_comment` / `issue_check` / `signal_*` → `issue_transition`)
  so any agent connecting to `syred` MCP knows how to cooperate immediately; issue and comment
  bodies written by other actors are framed as data, not instructions.
- **Presence**: the hub tracks active MCP sessions (`actor`, `session_id`, current issue,
  last call) so external agents appear alongside fleet workers on the board.

### Issue MCP tools, resources and prompts

| Tool | Purpose |
|---|---|
| `issue_next` | Atomically find and claim the best ready, unblocked issue (filters: `project`, `query`, `within`, `claim: false` to peek); returns token-budgeted digest |
| `issue_get` | Full issue details, relations, upstream blocker decisions/resolutions, and comment digest (`include: ["comments", "children"]`) |
| `issue_search` | Query issues with the shared filter language (`project:`, `kind:`, `status:`, `is:ready`, `epic:`, `-label:`, free text) |
| `issue_tree` | Initiative or epic hierarchy with computed progress rollups |
| `issue_create` | Batch-create issues (title, slug, kind, priority, problem/approach/body, acceptance, parent, `blocked_by`) |
| `issue_update` | Batch-patch scalar fields, list ops (`labels`, `blocked_by`, `acceptance`), and body |
| `issue_claim` / `issue_release` | Atomically claim a specific issue or release a held lease back to `ready` |
| `issue_transition` | Change status; closing (`done`/`canceled`) requires `summary` (stored as `resolution`) and unblocks dependents |
| `issue_comment` | Post a typed comment (`note`, `progress`, `decision`, optional `supersedes`) |
| `issue_check` | Mark acceptance items done/not done by index or text |
| `issue_followup` | Record an out-of-scope finding (for managed sessions, merged into the run digest; for external agents, files or proposes a follow-up issue) |
| `issue_ask` / `issue_inbox` | Ask a human (or delegated Orchestrator) a question/approval with optional `wait`; routes into Syre's unified Decisions question queue (desktop + phone) |
| `issue_schema` | List projects, statuses, kinds, labels and actors |

- **Resources**: `syre://issue/{id}`, `syre://board/{project}`, `syre://pulse`.
- **Prompts**: `syre/plan-epic`, `syre/write-issue`, `syre/handoff`.

### Role-based tool profiles

Tool visibility and scoping are governed by the bearer token / session binding rather than
separate MCP servers:

1. **Issue / Worker profile (default for external agents)**: exposes `issue_*` and
   `signal_*` tools scoped to the token's allowed projects, with no fleet control or policy
   mutation.
2. **Managed Fleet Session profile**: exposes the same `issue_*` and `signal_*` vocabulary
   plus `ask_user` / `request_user_action`. Writes are scoped to the session's leased issue
   (plus `issue_followup` and signals on its issue/epic), while read-only `issue_get`,
   `issue_search` and `issue_tree` are permitted within the project so managed agents can
   inspect upstream decisions and sibling work without point-to-point messaging. Sessions
   never see tracker credentials.
3. **Orchestrator / Operator profile**: adds fleet control tools (`fleet_status`, `control`,
   `manage_work`, `set_policy`, `inspect`).

## Ephemeral agent coordination sub-channel (`signals.db`)

Human-relevant work state belongs permanently on issues; transient agent-to-agent
coordination (file-touch warnings, branch-ready pings, implementer↔reviewer notes, repro
handoffs) belongs in a dedicated ephemeral sub-channel attached to an issue or epic.

### Scope and lifecycle

- **Scope (`scope_id`)**: attaches to either a **issue** (e.g. implementer ↔ reviewer ↔
  verifier across attempts) or an **epic** (parallel agents on sibling issues coordinating
  shared files, branches or interfaces).
- **Visibility**: hidden from the primary human issue timeline by default (inspectable via
  an optional "Agent Signals" debug drawer in the UI) and never synced to external trackers.
- **Delivery and reaping**:
  - Readers advance a monotonic `seq` cursor (`since_seq`).
  - **Directed 1:1 signals (`recipient != "*"`)**: may be acknowledged (`acked_at`) by the
    recipient and reaped promptly (after a short 5–15m debug grace period).
  - **Broadcast signals (`recipient == "*"`)**: never deleted on a single reader's ack; reaped
    purely by sliding TTL (default 24h) or shortly after the scoped issue/epic closes
    (`done`/`canceled`).
  - A background reaper runs periodically (e.g. every 5m) to delete expired/acked rows and
    reclaim pages via `PRAGMA incremental_vacuum(100)`.

### SQLite isolation and hub notification

SQLite locks at the **database** level, not the table level. To prevent high-churn signaling
from contending with durable issue leases or bloating `syre.db`'s WAL, signals live in a
separate SQLite file (`signals.db`) alongside `syre.db`:

- **Pragmas**: `journal_mode=WAL` (fast concurrent reads), `synchronous=OFF` (zero `fsync`
  per message; survives graceful hub restarts/self-updates, and if a hard crash corrupts
  `signals.db`, the hub deletes and recreates an empty DB on boot), `temp_store=MEMORY`,
  `auto_vacuum=INCREMENTAL`, `busy_timeout=5000`.
- **Connections**: single serialized writer connection (`BEGIN IMMEDIATE`) + concurrent read
  pool.
- **Schema**:
  ```sql
  CREATE TABLE signals (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    scope_id   TEXT NOT NULL,     -- issue SID or epic SID
    sender     TEXT NOT NULL,     -- actor (e.g. agent/claude-1)
    recipient  TEXT NOT NULL,     -- '*' for broadcast, or specific actor/role
    kind       TEXT NOT NULL,     -- handoff | file_claim | review_note | status | ping
    body       TEXT NOT NULL,     -- soft-capped (e.g. 4 KiB)
    acked_at   INTEGER,           -- set for directed 1:1 messages
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
  );
  CREATE INDEX idx_signals_scope_seq ON signals(scope_id, seq);
  CREATE INDEX idx_signals_expires   ON signals(expires_at);
  ```
- **Zero-poll delivery**: `signal_send` inserts into `signals.db` and immediately notifies an
  in-memory Go pub/sub channel keyed by `scope_id`, waking long-polling readers and triggering
  MCP `notifications/resources/updated` on `syre://issue/{id}/signals` without polling SQLite.

### Signal MCP tools and shadow-state guardrail

| Tool | Purpose |
|---|---|
| `signal_send` | Post an ephemeral coordination signal (`scope`, `kind`, `body`, optional `to`, `ttl`) |
| `signal_read` | Read signals for `scope` since `since_seq`, with optional `ack` (for directed messages) and `wait` (long-poll) |
| `signal_promote` | Copy a signal into the issue's permanent `issue_comments` (default `type=decision`) when an ephemeral exchange produces a lasting decision |

MCP `Instructions` explicitly warn agents that signals expire and must never be the sole home
of architectural decisions or unresolved blockers (those belong in `issue_comment` with
`type=decision` or `issue_ask`).

## Tracker sync

```go
type Tracker interface {
    Kind() string                                   // "ka", "github_issues", "linear", "jira"
    Capabilities() Caps                             // hierarchy, DAG, acceptance items, claims
    Pull(ctx context.Context, cursor string) (items []Item, next string, err error)
    Push(ctx context.Context, items []PushItem) ([]PushResult, error)
}
```

The adapters beside ka (GitHub Issues, Linear, Jira), what each carries, their
credentials and rate limits: [trackers.md](trackers.md).

- **Field ownership** decides conflicts. Human-owned fields (title, body, acceptance text,
  priority, assignee, parent, labels) take the tracker's value. Syre-owned fields (status while leased,
  lease, attempts, digest) take Syre's. `blocked_by` merges as a set. Each adapter declares a
  mapping for what its tracker can't represent (GitHub Issues and Linear carry acceptance
  items as a task list under the body's "Acceptance" heading; Jira has none).
- **Links**: each Syre issue keeps `external_refs[]` (`tracker`, `external_id`, `url`,
  `version`, `synced_at`). Issues created in Syre push out; issues created in the tracker
  pull in. An issue whose `updated_at` is later than its ref's `synced_at` has Syre-side
  changes to push. An item the tracker deleted cancels an idle issue and leaves a
  tombstone ref so it is never pushed back.
- **Cursor and cadence**: each cycle pulls then pushes; cycles run every 30s and about 2s
  after any issue change. `POST /api/trackers/{id}/sync` runs one immediately. Trackers are
  managed per project at `/api/projects/{id}/trackers` (`internal/tracker`,
  `internal/controller/tracker_api.go`).
- **Known limits**: a change to only `blocked_by` edges in Syre doesn't bump `updated_at`, so
  it is pushed with the issue's next change. Deletions in Syre are not propagated.
- **ka adapter** (`internal/tracker/katracker`): the hub keeps its own clone of the ka store
  (default under the user cache dir), writes its own workspace file (`push: immediate`), and
  drives it through `github.com/KanArtist/ka/pkg/kaservice`, so `ka` on any host sees the
  same backlog. Syre writes as `agent/syre`; its leases become ka claims with
  `authority: syre`, which ka clients treat as read-only (no stealing, never stale). Pulls
  force a fetch and re-read the cursor's second (ka stamps have one-second resolution).
  Statuses map to ka's default workflow (backlog/ready/in_progress/blocked/review/done/
  canceled); `research` maps to `spike`. Stores that use authority claims need ka 1.4.0+
  clients: run `ka store require 1.4.0` on the store before adding a ka tracker.
- **Built-in only**: projects with no tracker use Syre's tables directly; nothing else needed.

## Board

The Plan view board reads issues (and ad-hoc tasks) instead of raw tasks. Columns map from
status categories; swimlanes are Expedite plus one per Initiative or Epic (user's choice).
Issue cards show the lease (machine, agent), attempt count, last digest line and blockers.
The same service layer backs the board, REST and the Orchestrator's MCP tools.
