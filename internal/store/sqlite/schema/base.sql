-- Syre schema: the only schema file. Schema changes edit this file in place; a database
-- created from any other version of it is refused (see schema.go), never upgraded.
--
-- IDs: every entity table has two identifiers.
--   id  UUIDv7 primary key. Every foreign key column holds one, as do the hub<->worker
--       protocol and the web app's internal state. workers.id is syred's own
--       persistent UUID.
--   sid short typed ID from internal/ids, unique, shown to users (uppercase) and
--       accepted in API paths/URLs (lowercase) next to the id: t7qk3m task, cw47xk chat,
--       m… machine, p… project, r… repo, i… issue,
--       h… hold, rq… user request, q… question, o… override request, v… veto,
--       dr… policy directive.
-- Event/log/child tables keep integer or composite keys. External identities live in
-- their own columns: chat_sessions.agent_session_id (the agent CLI's session) and
-- tasks.external_id (the worker's key for a discovered session).

CREATE TABLE workers (
    id               TEXT PRIMARY KEY,
    sid              TEXT NOT NULL UNIQUE,
    name             TEXT NOT NULL,
    host_group       TEXT NOT NULL,
    os               TEXT NOT NULL,
    arch             TEXT NOT NULL,
    isolation        TEXT NOT NULL DEFAULT 'host',
    permission_mode  TEXT NOT NULL DEFAULT 'full_access',
    agents_json      TEXT NOT NULL,
    tags_json        TEXT NOT NULL,
    status           TEXT NOT NULL,
    version          TEXT NOT NULL DEFAULT '',
    facts_json       TEXT NOT NULL DEFAULT '',
    facts_updated_at TEXT,
    last_seen_at     TEXT NOT NULL,
    -- How the hub (re)starts this machine's syred (store.Launch*): '' started by hand /
    -- unknown, 'local' the hub's own host (syred install), 'ssh' syred install over SSH
    -- to ssh_target, 'guest' a guest the hub runs (internal/guest).
    launch           TEXT NOT NULL DEFAULT '',
    ssh_target       TEXT NOT NULL DEFAULT '',
    -- Last start attempt: '' (none pending / connected), 'starting', 'failed'.
    launch_state     TEXT NOT NULL DEFAULT '',
    launch_error     TEXT NOT NULL DEFAULT '',
    launch_at        TEXT,
    -- Drained machines finish their current work and receive nothing new.
    drained          INTEGER NOT NULL DEFAULT 0,
    drained_at       TEXT,
    -- Per-machine default terminal shell ID ('' = worker default).
    default_shell       TEXT NOT NULL DEFAULT '',
    -- Windows: configure agent CLI shell tools to use Git Bash when available (1 = on).
    agents_use_git_bash INTEGER NOT NULL DEFAULT 1,
    -- Machine policy (SYR-BJDY6): a machine's standing rules for new work, as
    -- protocol.MachinePolicy JSON ('' = none). Set by the user in the UI or CLI, audited.
    policy_json      TEXT NOT NULL DEFAULT '',
    -- Host-proxied guest machines (WSL, containers, macOS VMs) under their parent host.
    parent_worker_id TEXT NOT NULL DEFAULT '',
    guest_kind       TEXT NOT NULL DEFAULT '',
    guest_target     TEXT NOT NULL DEFAULT ''
);

-- Operator labels, machine groups and Orchestrator chat scope (SYR-FJA2T).
-- Labels are the user's own tags for a machine ("Work", "Gaming hardware"), kept on the hub
-- so they survive reconnects and need no change on the machine; they sit beside the
-- daemon's config tags and are never merged into them. A group is a saved set of machines.
-- Deleting a machine drops its labels and its group memberships.
CREATE TABLE machine_labels (
    worker_id   TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    label       TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    PRIMARY KEY (worker_id, label)
);
CREATE INDEX idx_machine_labels_label ON machine_labels(label);

CREATE TABLE machine_groups (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
);

CREATE TABLE machine_group_members (
    group_id    TEXT NOT NULL REFERENCES machine_groups(id) ON DELETE CASCADE,
    worker_id   TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, worker_id)
);
CREATE INDEX idx_machine_group_members_worker ON machine_group_members(worker_id);

CREATE TABLE projects (
    id            TEXT PRIMARY KEY,
    sid           TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    is_default    INTEGER NOT NULL DEFAULT 0,
    -- headline is the project's current goal, set by the orchestrator (set_narration).
    headline      TEXT NOT NULL DEFAULT '',
    headline_at   TEXT,
    -- Autonomy defaults (docs/design/work.md).
    autonomy_json TEXT NOT NULL DEFAULT '{}',
    -- Autopilot Play toggle and explicit pause override (blocks global autopilot when 1).
    autopilot        INTEGER NOT NULL DEFAULT 0,
    autopilot_paused INTEGER NOT NULL DEFAULT 0,
    -- Delivery overrides (SYR-H50YW): '' inherits global default.
    delivery_mode TEXT NOT NULL DEFAULT '',
    merge_style   TEXT NOT NULL DEFAULT '',
    -- Scheduling policy overrides (SYR-RMP1P): '' / NULL inherit fleet default.
    dispatch_unit TEXT NOT NULL DEFAULT '',
    epic_affinity INTEGER,
    -- Per-stage model/subscription routing overrides (SYR-7PHCM): '' inherits fleet default.
    routing_policy_json TEXT NOT NULL DEFAULT '',
    -- Per-category failure recovery ladder overrides (SYR-8D5WZ): '' inherits fleet default.
    recovery_policy_json TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    -- Per-project concurrency cap (SYR-WZGZ6): at most this many of the project's tasks and
    -- issue runs at once across the fleet; 0 = no cap. Extra work waits in the queue.
    max_concurrent INTEGER NOT NULL DEFAULT 0,
    -- hermetic_container (SYR-4HJ5Q): a project's sessions run in a container built from
    -- this image reference or this Containerfile (a path in the repo); both empty = off.
    container_image TEXT NOT NULL DEFAULT '',
    containerfile   TEXT NOT NULL DEFAULT '',
    -- Branch-name template (SYR-3XZER), e.g. "{type}/{ref}-{slug}"; '' = the fleet
    -- default (setting branch_template), else Syre's own default.
    branch_template TEXT NOT NULL DEFAULT ''
);
-- Project names are unique ignoring case.
CREATE UNIQUE INDEX idx_projects_name_nocase ON projects(name COLLATE NOCASE);

-- Fleet-wide repository registry keyed by remote_url (docs/design/work.md), or hosted by
-- the hub (docs/design/githost.md); projects
-- link repos through project_repos. Per-machine checkouts are reported by
-- daemons as facts, not stored here.
CREATE TABLE repos (
    id             TEXT PRIMARY KEY,
    sid            TEXT NOT NULL UNIQUE,
    name           TEXT NOT NULL,
    -- What the repo is known by (store.RepoIdentity): 'remote' (remote_url) or 'hosted'
    -- (the hub hosts it, internal/githost; remote_url is then '').
    identity       TEXT NOT NULL DEFAULT 'remote' CHECK (identity IN ('remote', 'hosted')),
    remote_url     TEXT NOT NULL,
    -- gitutil.NormalizeRemoteURL(remote_url), so two spellings of one remote are one
    -- repo ('' for a hosted repo); the store writes it with remote_url.
    remote_key     TEXT NOT NULL,
    default_branch TEXT NOT NULL DEFAULT '',
    -- The repo's pipeline (TOML, internal/pipeline/spec) for a repo that cannot carry
    -- .syre/pipeline.toml; '' = the repo's own file, if any (docs/design/factory.md).
    pipeline       TEXT NOT NULL DEFAULT '',
    -- Delivery overrides (SYR-H50YW): '' inherits project / global default.
    delivery_mode  TEXT NOT NULL DEFAULT '',
    merge_style    TEXT NOT NULL DEFAULT '',
    created_at     TEXT NOT NULL,
    CHECK ((identity = 'hosted') = (remote_url = ''))
);
CREATE UNIQUE INDEX idx_repos_remote_key ON repos(remote_key) WHERE remote_key != '';

-- Many-to-many link between projects and repos.
CREATE TABLE project_repos (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_id    TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_project_repos_repo ON project_repos(repo_id);

-- Dismissed discovered repositories, never prompted for again.
CREATE TABLE ignored_repos (
    key        TEXT PRIMARY KEY,
    remote_url TEXT NOT NULL DEFAULT '',
    path       TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

-- Work items (docs/design/work.md): ka fields plus Syre runtime fields.
CREATE TABLE issues (
    id                 TEXT PRIMARY KEY,
    sid                TEXT NOT NULL UNIQUE,
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    parent_id          TEXT REFERENCES issues(id) ON DELETE SET NULL,
    kind               TEXT NOT NULL, -- initiative | epic | feature | bug | chore | spike
    title              TEXT NOT NULL,
    body               TEXT NOT NULL DEFAULT '',
    acceptance_json    TEXT NOT NULL DEFAULT '[]',
    labels_json        TEXT NOT NULL DEFAULT '[]',
    priority           TEXT NOT NULL DEFAULT 'P2', -- P0 | P1 | P2 | P3
    status             TEXT NOT NULL DEFAULT 'backlog', -- backlog | ready | running | awaiting_decision | review | done | failed | canceled
    orphan_policy      TEXT NOT NULL DEFAULT 'requeue', -- requeue | fail
    hints_json         TEXT NOT NULL DEFAULT '{}',
    steering_note      TEXT NOT NULL DEFAULT '',
    queue_rank         INTEGER NOT NULL DEFAULT 0,
    verify_cmd         TEXT NOT NULL DEFAULT '',
    -- 1 when the issue's latest run changed .syre/: only a person's Approve accepts it,
    -- and optimistic chaining does not treat it as a satisfied blocker.
    syre_changed       INTEGER NOT NULL DEFAULT 0,
    autonomy_json      TEXT NOT NULL DEFAULT '{}',
    attempt            INTEGER NOT NULL DEFAULT 0,
    lease_worker_id    TEXT NOT NULL DEFAULT '',
    lease_task_id      TEXT NOT NULL DEFAULT '',
    lease_expires_at   TEXT,
    lease_heartbeat_at TEXT,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    -- Issue bus (docs/design/work.md): required non-unique slug, optional per-project
    -- unique external issue ID (Jira, Linear, GitHub, etc.), assignee, and lease holder.
    slug               TEXT NOT NULL CHECK (slug != ''),
    external_id        TEXT NOT NULL DEFAULT '',
    assignee           TEXT NOT NULL DEFAULT '',
    lease_holder_type  TEXT NOT NULL DEFAULT '',
    lease_actor        TEXT NOT NULL DEFAULT '',
    lease_session_id   TEXT NOT NULL DEFAULT '',
    -- version counts writes of the row: every UPDATE of issues adds one, and
    -- UpdateIssue writes only over the version it read (a timestamp is no version: two
    -- writes in one clock tick carry the same one).
    version            INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_issues_project ON issues(project_id, status, priority, created_at);
CREATE INDEX idx_issues_parent ON issues(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX idx_issues_status ON issues(status, priority, created_at);
CREATE INDEX idx_issues_lease_expires ON issues(lease_expires_at) WHERE lease_expires_at IS NOT NULL;
CREATE INDEX idx_issues_lease_worker ON issues(lease_worker_id) WHERE lease_worker_id != '';
CREATE INDEX idx_issues_lease_session ON issues(lease_session_id) WHERE lease_session_id != '';
CREATE INDEX idx_issues_assignee ON issues(assignee) WHERE assignee != '';
CREATE UNIQUE INDEX idx_issues_project_external_id ON issues(project_id, LOWER(external_id)) WHERE external_id != '';
CREATE INDEX idx_issues_external_id ON issues(LOWER(external_id)) WHERE external_id != '';

-- An issue's "Run on" (SYR-0M4QQ): where its work may be placed, as a MachineTarget like
-- an Orchestrator chat's scope. No row means all machines.
CREATE TABLE issue_scopes (
    issue_id   TEXT PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
    scope_json  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

-- DAG dependency edges: issue_id is blocked by blocked_by_id. Cycles are rejected in the store.
CREATE TABLE issue_edges (
    issue_id     TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    blocked_by_id TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    created_at    TEXT NOT NULL,
    PRIMARY KEY (issue_id, blocked_by_id),
    CHECK (issue_id != blocked_by_id)
) WITHOUT ROWID;
CREATE INDEX idx_issue_edges_blocker ON issue_edges(blocked_by_id);

-- Per-issue bindings to one or more repos in the registry.
CREATE TABLE issue_repo_bindings (
    issue_id     TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    repo_id       TEXT NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    base_branch   TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (issue_id, repo_id)
) WITHOUT ROWID;
CREATE INDEX idx_issue_repo_bindings_repo ON issue_repo_bindings(repo_id);

-- External tracker links (ka, github-projects, jira, linear, etc.).
CREATE TABLE external_refs (
    issue_id   TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    tracker     TEXT NOT NULL,
    external_id TEXT NOT NULL,
    url         TEXT NOT NULL DEFAULT '',
    version     TEXT NOT NULL DEFAULT '',
    -- synced_at is the issue's updated_at as of the last pull or push for this ref;
    -- a later updated_at means Syre changed the issue and it needs pushing.
    synced_at   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (issue_id, tracker, external_id)
) WITHOUT ROWID;
CREATE INDEX idx_external_refs_lookup ON external_refs(tracker, external_id);
CREATE INDEX idx_external_refs_external_id ON external_refs(LOWER(external_id));

-- External trackers synced into a project's work (docs/design/work.md#tracker-sync).
-- id is also the tracker name stored in external_refs.tracker.
CREATE TABLE trackers (
    id           TEXT PRIMARY KEY,
    project_id   TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL,
    config_json  TEXT NOT NULL DEFAULT '{}',
    cursor       TEXT NOT NULL DEFAULT '',
    enabled      INTEGER NOT NULL DEFAULT 1,
    last_pull_at TEXT NOT NULL DEFAULT '',
    last_push_at TEXT NOT NULL DEFAULT '',
    last_error   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL
);
CREATE INDEX idx_trackers_project ON trackers(project_id);

-- Short comments on issues posted by agent sessions or operators. kind: note | progress |
-- decision | question | answer | resolution; supersedes names the comment it replaces.
CREATE TABLE issue_comments (
    id         TEXT PRIMARY KEY,
    issue_id  TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    author     TEXT NOT NULL DEFAULT '',
    body       TEXT NOT NULL,
    created_at TEXT NOT NULL,
    kind       TEXT NOT NULL DEFAULT 'note',
    supersedes TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_issue_comments_issue ON issue_comments(issue_id, created_at ASC);
CREATE INDEX idx_issue_comments_kind ON issue_comments(issue_id, kind, created_at ASC);

-- Append-only issue events, for auditing and cursored consumption (issue bus).
CREATE TABLE issue_events (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    issue_id    TEXT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    actor        TEXT NOT NULL DEFAULT '',
    session_id   TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at   TEXT NOT NULL
);
CREATE INDEX idx_issue_events_issue_seq ON issue_events(issue_id, seq);

CREATE TABLE tasks (
    id                 TEXT PRIMARY KEY,
    sid                TEXT NOT NULL UNIQUE,
    -- external_id is the worker's stable key for a passively discovered session ('' otherwise).
    external_id        TEXT NOT NULL DEFAULT '',
    worker_id          TEXT REFERENCES workers(id),
    worker_pinned      INTEGER NOT NULL DEFAULT 0,
    selector_json      TEXT NOT NULL DEFAULT '',
    project_id         TEXT NOT NULL DEFAULT '00000000-0000-7000-8000-000000000001',
    repo_id            TEXT NOT NULL DEFAULT '',
    origin             TEXT NOT NULL DEFAULT 'orchestrator',
    session_kind       TEXT NOT NULL DEFAULT 'chat',
    agent              TEXT NOT NULL,
    model              TEXT NOT NULL DEFAULT '',
    workdir            TEXT NOT NULL,
    effective_dir      TEXT NOT NULL DEFAULT '',
    branch             TEXT NOT NULL DEFAULT '',
    mode               TEXT NOT NULL DEFAULT 'oneshot',
    permission_mode    TEXT NOT NULL DEFAULT 'full_access',
    orphan_policy      TEXT NOT NULL DEFAULT 'fail',
    prompt             TEXT NOT NULL,
    start_payload_json TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL,
    summary            TEXT NOT NULL DEFAULT '',
    git_summary_json   TEXT NOT NULL DEFAULT '',
    digest_json        TEXT NOT NULL DEFAULT '',
    followups_json     TEXT NOT NULL DEFAULT '',
    checkouts_json     TEXT NOT NULL DEFAULT '',
    checkouts_cleaned_at TEXT,
    exit_code          INTEGER,
    -- cause_json is the store.Cause of the last status transition (who and how sure).
    cause_json         TEXT NOT NULL DEFAULT '',
    -- suspended_by: '' | 'user' | 'pause' (Resume after Pause everything only restores 'pause').
    suspended_by       TEXT NOT NULL DEFAULT '',
    -- parent_chat_id is the orchestrator/agent chat that dispatched the task ('' otherwise).
    parent_chat_id     TEXT NOT NULL DEFAULT '',
    -- title is a short name for the task (dispatch_task title); narration is the
    -- orchestrator's one-line "now" for it (set_narration).
    title              TEXT NOT NULL DEFAULT '',
    narration          TEXT NOT NULL DEFAULT '',
    narration_at       TEXT,
    -- issue_id / issue_title: optional link to a Syre or external issue the task works on.
    issue_id          TEXT NOT NULL DEFAULT '',
    issue_title       TEXT NOT NULL DEFAULT '',
    -- keep: the user pinned the task ("Keep"); retention never compacts it.
    -- compacted_at: when retention dropped its verbose events, keeping the milestones
    -- (see store.TaskEventKeepKinds). Cleared when the task runs again.
    keep               INTEGER NOT NULL DEFAULT 0,
    compacted_at       TEXT,
    created_at         TEXT NOT NULL,
    started_at         TEXT,
    completed_at       TEXT,
    -- The highest memory and CPU the task's processes reached (0: never sampled).
    peak_rss_mb        INTEGER NOT NULL DEFAULT 0,
    peak_cpu_pct       REAL NOT NULL DEFAULT 0,
    -- Work key (SYR-2BE8M): project / epic or issue / repo [/ kind], or the dispatcher's
    -- own, and the kind of work, recorded at dispatch so history, profiles and placement
    -- attach to the task from the start.
    work_key           TEXT NOT NULL DEFAULT '',
    work_kind          TEXT NOT NULL DEFAULT '',
    -- The app that started an observed session, as its agent records it (SYR-CT9D4):
    -- copilot's client_name ("vscode-agent-host", "github/cli", ...). '' for Syre's own
    -- tasks or when unknown.
    client             TEXT NOT NULL DEFAULT '',
    -- The observed session's row its conversation went on in (claude moving it to a
    -- background session); '' when it didn't.
    continued_in_task_id TEXT NOT NULL DEFAULT '',
    -- The status a direct session found its issue in when it moved it to running
    -- (SYR-80X5C), so the issue goes back there if the session ends with nothing to
    -- review. '' when the session didn't move its issue.
    issue_from        TEXT NOT NULL DEFAULT '',
    -- Owning parent task when an observed session was spawned inside another session's
    -- process tree (SYR-G7MTJ).
    parent_task_id     TEXT NOT NULL DEFAULT '',
    -- A chat session's last turn end and the last activity its agent reported (the
    -- chat the user started on an issue; docs/design/work-context.md). NULL until then.
    turn_ended_at      TEXT,
    agent_active_at    TEXT
);
CREATE INDEX idx_tasks_status ON tasks(status, created_at DESC);
CREATE INDEX idx_tasks_worker ON tasks(worker_id, status);
CREATE INDEX idx_tasks_created ON tasks(created_at DESC);
CREATE INDEX idx_tasks_worker_created ON tasks(worker_id, created_at DESC);
CREATE INDEX idx_tasks_project ON tasks(project_id, repo_id);
CREATE INDEX idx_tasks_issue ON tasks(issue_id) WHERE issue_id != '';
CREATE UNIQUE INDEX idx_tasks_external ON tasks(worker_id, external_id) WHERE external_id != '';
-- Retention candidates: finished tasks not compacted yet, oldest first.
CREATE INDEX idx_tasks_compact ON tasks(completed_at) WHERE compacted_at IS NULL AND completed_at IS NOT NULL;
CREATE INDEX idx_tasks_work_key ON tasks(work_key) WHERE work_key != '';
-- Live chat-mode tasks per machine (ListActiveSessionHolders, the placement gate).
CREATE INDEX idx_tasks_live ON tasks(worker_id) WHERE mode = 'chat' AND origin != 'direct' AND status NOT IN ('completed', 'failed', 'canceled');
-- Issue tasks whose checkouts are still to be cleaned up (ListTasksPendingCheckoutCleanup;
-- the condition matches the query word for word).
CREATE INDEX idx_tasks_checkout_cleanup ON tasks(created_at) WHERE issue_id != '' AND checkouts_json != '' AND checkouts_cleaned_at IS NULL;

-- Requirements a dispatcher declared for a work key: later work of the same key inherits
-- them when it declares none.
CREATE TABLE work_requirements (
    work_key          TEXT PRIMARY KEY,
    requirements_json TEXT NOT NULL,
    set_by            TEXT NOT NULL DEFAULT '',
    updated_at        TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE task_events (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    message    TEXT NOT NULL,
    meta_json  TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX idx_task_events_task ON task_events(task_id, id ASC);

CREATE TABLE chat_sessions (
    id               TEXT PRIMARY KEY,
    sid              TEXT NOT NULL UNIQUE,
    title            TEXT NOT NULL,
    backend          TEXT NOT NULL DEFAULT 'agent',
    provider         TEXT NOT NULL,
    model            TEXT NOT NULL,
    worker_id        TEXT NOT NULL DEFAULT '',
    agent            TEXT NOT NULL DEFAULT '',
    account_id       TEXT NOT NULL DEFAULT '',
    effort           TEXT NOT NULL DEFAULT '',
    approval_mode    TEXT NOT NULL DEFAULT '',
    cwd              TEXT NOT NULL DEFAULT '',
    agent_session_id TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL DEFAULT '',
    fleet_tools      INTEGER NOT NULL DEFAULT 0,
    last_error_json  TEXT NOT NULL DEFAULT '',
    mcp_token_hash   TEXT NOT NULL DEFAULT '',
    cause_json       TEXT NOT NULL DEFAULT '',
    suspended_by     TEXT NOT NULL DEFAULT '',
    suspended_prev   TEXT NOT NULL DEFAULT '', -- status to restore on resume
    -- notes_cursor: the last fleet_events.id already delivered to this chat as a note.
    notes_cursor     INTEGER NOT NULL DEFAULT 0,
    -- Side-conversation answerers (hidden chats): question_id is the question the chat
    -- answers about; fork_of is the chat whose agent session it forked ('' for the
    -- orchestrator fallback). Hidden chats never appear in the chat list.
    question_id      TEXT NOT NULL DEFAULT '',
    fork_of          TEXT NOT NULL DEFAULT '',
    -- Optional linkage when this chat session works on a task / issue.
    task_id          TEXT NOT NULL DEFAULT '',
    issue_id        TEXT NOT NULL DEFAULT '',
    -- Retention (SYR-CSCWP). keep: pinned by the user, never compacted. Retention drops
    -- the bulky events (tool calls, reasoning, plans, usage; see store.ChatEventKeepKinds)
    -- of turns older than the detail period: compacted_seq is the last seq it covered,
    -- compacted_before the age cutoff it used and compacted_at when it last dropped
    -- something. compact_next_at is the created_at of the first event after
    -- compacted_seq (NULL when there is none), so candidates are found by index.
    keep             INTEGER NOT NULL DEFAULT 0,
    compacted_seq    INTEGER NOT NULL DEFAULT 0,
    compacted_before TEXT,
    compacted_at     TEXT,
    compact_next_at  TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL,
    project_id       TEXT NOT NULL DEFAULT '00000000-0000-7000-8000-000000000001',
    -- Ownership (SYR-2HEVD): origin and parent_chat_id tell Orchestrator / autopilot /
    -- review-managed chats from direct chats.
    origin           TEXT NOT NULL DEFAULT '',
    parent_chat_id   TEXT NOT NULL DEFAULT '',
    -- Cumulative session token totals (SYR-11CYM), so transcript paging and retention
    -- compaction never lose them.
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens   INTEGER NOT NULL DEFAULT 0,
    cache_create_tokens INTEGER NOT NULL DEFAULT 0,
    -- How the title was set ('default', 'prompt', 'agent', 'user'): blank chats auto-title
    -- on their first prompt and upgrade to agent-suggested titles without ever overwriting
    -- explicit user or issue titles.
    title_source     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_chat_sessions_updated ON chat_sessions(updated_at DESC);
CREATE INDEX idx_chat_sessions_compact ON chat_sessions(compact_next_at) WHERE compact_next_at IS NOT NULL;
CREATE INDEX idx_chat_sessions_worker ON chat_sessions(worker_id, status);
CREATE INDEX idx_chat_sessions_project ON chat_sessions(project_id, updated_at DESC);
-- A task's and an issue's chats, looked up per leased issue per heartbeat.
CREATE INDEX idx_chat_sessions_task ON chat_sessions(task_id, updated_at DESC);
CREATE INDEX idx_chat_sessions_issue ON chat_sessions(issue_id, updated_at DESC);
-- Agent chats mid-turn per machine (ListActiveSessionHolders).
CREATE INDEX idx_chat_sessions_live ON chat_sessions(worker_id) WHERE backend = 'agent' AND fleet_tools = 0 AND status IN ('starting', 'working', 'awaiting_decision');

-- A chat's scope limits where the Orchestrator may send work (SYR-FJA2T); no row means
-- all machines.
-- Stall handling (docs/design/stall-handling.md): the hub's record of one agent chat's
-- quiet clock, declared wait and stall ladder (notes sent, interrupt, Orchestrator wake,
-- stalled ending), as JSON. It survives hub restarts so a declared wait is still honoured
-- and a ladder does not start over.
CREATE TABLE session_stalls (
    chat_id    TEXT PRIMARY KEY REFERENCES chat_sessions(id) ON DELETE CASCADE,
    stall_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE chat_scopes (
    chat_id     TEXT PRIMARY KEY REFERENCES chat_sessions(id) ON DELETE CASCADE,
    scope_json  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

-- An Orchestrator chat's own workspace folder (SYR-W3SVZ): home-relative, "/" between parts,
-- overriding the fleet workspace folder for work the chat sends to several machines. No
-- row means the fleet default.
CREATE TABLE chat_work_folders (
    chat_id     TEXT PRIMARY KEY REFERENCES chat_sessions(id) ON DELETE CASCADE,
    folder      TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

CREATE TABLE chat_messages (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    role       TEXT NOT NULL,
    content    TEXT NOT NULL,
    tool_json  TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX idx_chat_messages_session ON chat_messages(session_id, id ASC);
CREATE INDEX idx_chat_messages_user_created ON chat_messages(created_at) WHERE role = 'user';

CREATE TABLE chat_events (
    chat_id    TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    seq        INTEGER NOT NULL,
    turn_id    TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL,
    json       TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, seq)
);
CREATE INDEX idx_chat_events_turn ON chat_events(chat_id, turn_id);

-- Tool call detail (SYR-3K9GB, SYR-4BX4X): an edit call's full input and the files it
-- changed (before/after snapshots, JSON), kept out of chat_events and served when a
-- viewer opens. seq is the chat event that first carried it, so compaction drops it
-- with the tool-call events; bytes counts toward the chat's detail budget.
CREATE TABLE chat_tool_details (
    chat_id         TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    tool_call_id    TEXT NOT NULL,
    seq             INTEGER NOT NULL,
    input           TEXT NOT NULL DEFAULT '',
    input_truncated INTEGER NOT NULL DEFAULT 0,
    files_json      TEXT NOT NULL DEFAULT '',
    bytes           INTEGER NOT NULL DEFAULT 0,
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (chat_id, tool_call_id)
);
CREATE INDEX idx_chat_tool_details_seq ON chat_tool_details(chat_id, seq);

-- Inline chat images (SYR-5FQ0H): image bytes sent by an agent (e.g. ACP image
-- content or Claude MCP screenshots) kept out of chat_events and served as thumbnails
-- through GET /api/{chats,tasks}/{id}/image?id=. seq is the chat event that first
-- carried it, so compaction drops it with the event; bytes counts toward the chat's
-- image budget.
CREATE TABLE chat_images (
    chat_id    TEXT NOT NULL REFERENCES chat_sessions(id) ON DELETE CASCADE,
    image_id   TEXT NOT NULL,
    seq        INTEGER NOT NULL,
    media_type TEXT NOT NULL,
    data       BLOB NOT NULL,
    bytes      INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    PRIMARY KEY (chat_id, image_id)
);
CREATE INDEX idx_chat_images_seq ON chat_images(chat_id, seq);

-- One row per loop iteration of an issue or ad-hoc task (docs/design/autopilot.md).
-- A self-repair turn or a requeue inserts a new attempt number; it does not overwrite
-- the previous row. issue_id is NULL for ad-hoc tasks. status '' means still open.
CREATE TABLE attempts (
    id               TEXT PRIMARY KEY,
    issue_id        TEXT REFERENCES issues(id) ON DELETE CASCADE,
    task_id          TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    chat_id          TEXT REFERENCES chat_sessions(id) ON DELETE SET NULL,
    attempt          INTEGER NOT NULL,
    worker_id        TEXT NOT NULL DEFAULT '',
    account_id       TEXT NOT NULL DEFAULT '',
    agent            TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    queued_at        TEXT,
    started_at       TEXT,
    ended_at         TEXT,
    queue_wait_s     INTEGER,
    duration_s       INTEGER,
    exit_code        INTEGER,
    status           TEXT NOT NULL DEFAULT '',
    failure_category TEXT NOT NULL DEFAULT '',
    verify_cmd       TEXT NOT NULL DEFAULT '',
    verify_exit      INTEGER,
    verify_passed    INTEGER,
    verify_failed    INTEGER,
    tokens_in        INTEGER NOT NULL DEFAULT 0,
    tokens_out       INTEGER NOT NULL DEFAULT 0,
    cost_usd         REAL,
    git_json         TEXT NOT NULL DEFAULT '',
    -- Provider-disable substitution note.
    substitution     TEXT NOT NULL DEFAULT '',
    -- Work profiles (SYR-VYFYX): each ended attempt is stamped with its work key (project /
    -- epic or issue / repo), the machine class it ran on (os / arch / RAM tier
    -- [/ isolation]) and its resource use from the metric history.
    work_key         TEXT NOT NULL DEFAULT '',
    machine_class    TEXT NOT NULL DEFAULT '',
    peak_rss_mb      INTEGER NOT NULL DEFAULT 0,
    cpu_s            REAL NOT NULL DEFAULT 0,
    -- Task migration (SYR-M7HZ5): why the attempt started ('' for a normal run,
    -- 'migration' when a task moved to another machine), the attempt it continues, and a
    -- line of detail (where it moved from, or why the move failed).
    cause            TEXT NOT NULL DEFAULT '',
    prev_attempt_id  TEXT NOT NULL DEFAULT '',
    detail           TEXT NOT NULL DEFAULT '',
    CHECK (status IN ('', 'review', 'awaiting_decision', 'failed', 'completed', 'canceled'))
);
CREATE INDEX idx_attempts_task ON attempts(task_id, attempt);
CREATE UNIQUE INDEX idx_attempts_issue_n ON attempts(issue_id, attempt) WHERE issue_id IS NOT NULL;
CREATE UNIQUE INDEX idx_attempts_adhoc_n ON attempts(task_id, attempt) WHERE issue_id IS NULL;
CREATE INDEX idx_attempts_work_key ON attempts(work_key, machine_class, ended_at) WHERE work_key != '';
-- Attempts have no retention: ListAttemptsEndedSince reads a window by end time.
CREATE INDEX idx_attempts_ended ON attempts(ended_at, id) WHERE ended_at IS NOT NULL;

-- Work profiles, recomputed from the recent attempts of a (work key, machine class) each
-- time one of them ends.
CREATE TABLE work_profiles (
    work_key        TEXT NOT NULL,
    machine_class   TEXT NOT NULL,
    profile_json    TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    PRIMARY KEY (work_key, machine_class)
) WITHOUT ROWID;

-- The last probe of each subscription (subscriptions): login state, plan,
-- usage windows and models, as read by its keeper machine (worker_id). One row per
-- subscription, fleet-wide.
CREATE TABLE agent_accounts (
    account_id TEXT PRIMARY KEY REFERENCES subscriptions(id) ON DELETE CASCADE,
    worker_id  TEXT NOT NULL,
    json       TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- Machine vitals and load, in three tiers (SYR-WY5F2; docs/design/activity.md). At most
-- ~2.9k raw + 720 hourly + 365 daily rows per machine, however old it is.
--
-- Raw tier: one row per machine per 15-second bucket (t: unix seconds, a multiple of 15)
-- holding the mean of the n heartbeats in it (memory and swap in MB), the GPU mean over
-- the gpu_n heartbeats that had a reading (NULL when none did), and the mean and max
-- smoothed load with the cause at the max. n lets a bucket flushed twice (hub restart)
-- merge into a correct mean. Kept 12 hours.
CREATE TABLE machine_vitals (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    t         INTEGER NOT NULL,
    n         INTEGER NOT NULL,
    cpu       REAL NOT NULL,
    loadavg   REAL NOT NULL,
    mem       REAL NOT NULL,
    mem_total INTEGER NOT NULL,
    swap      REAL NOT NULL,
    gpu_n     INTEGER NOT NULL DEFAULT 0,
    gpu       REAL,
    load      REAL NOT NULL,
    load_max  REAL NOT NULL,
    cause     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (worker_id, t)
) WITHOUT ROWID;
CREATE INDEX idx_machine_vitals_t ON machine_vitals(t);

-- Roll-up tiers: min / sample-weighted mean / max per metric over an hour (period 3600,
-- kept 30 days) or a UTC day (period 86400, kept 365 days), t the period start. Hourly
-- rows are recomputed from the raw tier and daily rows from the hourly tier, so rolling
-- up again (late, twice, after a gap) rewrites the same values.
CREATE TABLE machine_vitals_rollup (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    period    INTEGER NOT NULL,
    t         INTEGER NOT NULL,
    n         INTEGER NOT NULL,
    cpu_min   REAL NOT NULL,
    cpu_avg   REAL NOT NULL,
    cpu_max   REAL NOT NULL,
    loadavg_min REAL NOT NULL,
    loadavg_avg REAL NOT NULL,
    loadavg_max REAL NOT NULL,
    mem_min   REAL NOT NULL,
    mem_avg   REAL NOT NULL,
    mem_max   REAL NOT NULL,
    mem_total INTEGER NOT NULL,
    swap_min  REAL NOT NULL,
    swap_avg  REAL NOT NULL,
    swap_max  REAL NOT NULL,
    gpu_n     INTEGER NOT NULL DEFAULT 0,
    gpu_min   REAL,
    gpu_avg   REAL,
    gpu_max   REAL,
    load_min  REAL NOT NULL,
    load_avg  REAL NOT NULL,
    load_max  REAL NOT NULL,
    cause     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (worker_id, period, t)
) WITHOUT ROWID;
CREATE INDEX idx_machine_vitals_rollup_t ON machine_vitals_rollup(period, t);

-- Metric history (SYR-PEEBE): per-session and agent/other load series from the
-- daemons' process attribution, in 1-minute rows (period 60) rolled up into hourly
-- rows (period 3600). Subjects: task:<id>, chat:<id>, observed:<worker>/<external id>,
-- agent:<worker>, other:<worker>. Averages are sample-weighted (n heartbeats).
CREATE TABLE metric_samples (
    subject   TEXT NOT NULL,
    period    INTEGER NOT NULL,
    t         INTEGER NOT NULL,
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    n         INTEGER NOT NULL,
    cpu_avg   REAL NOT NULL,
    cpu_max   REAL NOT NULL,
    rss_avg   REAL NOT NULL,
    rss_max   REAL NOT NULL,
    procs_max INTEGER NOT NULL,
    PRIMARY KEY (subject, period, t)
) WITHOUT ROWID;
CREATE INDEX idx_metric_samples_period_t ON metric_samples(period, t);
CREATE INDEX idx_metric_samples_worker ON metric_samples(worker_id, period, t);

-- Each machine's durable outbound spool as the hub applied it (SYR-VZR9F,
-- docs/design/spool.md): applied_seq is the highest daemon seq of epoch the hub applied.
-- Records that append (chat events, task events, usage, vitals) advance it in the same
-- transaction, so a replay after a hub crash never applies them twice.
CREATE TABLE worker_spool (
    worker_id   TEXT PRIMARY KEY REFERENCES workers(id) ON DELETE CASCADE,
    epoch       TEXT NOT NULL DEFAULT '',
    applied_seq INTEGER NOT NULL DEFAULT 0,
    updated_at  TEXT NOT NULL
) WITHOUT ROWID;

-- Per-call token usage, kept 30 days (retention_usage_days); older calls are folded into
-- usage_daily.
CREATE TABLE usage_events (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    account_id    TEXT NOT NULL DEFAULT '',
    input_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL
);
CREATE INDEX idx_usage_events_time ON usage_events(created_at);

-- Daily usage totals per provider/model/account (day: UTC YYYY-MM-DD), rolled up from
-- usage_events by retention and kept a year (retention_usage_daily_days). Each roll-up
-- batch adds its calls here and deletes them from usage_events in one transaction, so a
-- restart never counts a call twice.
CREATE TABLE usage_daily (
    day           TEXT NOT NULL,
    provider      TEXT NOT NULL,
    model         TEXT NOT NULL,
    account_id    TEXT NOT NULL DEFAULT '',
    input_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    requests      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, provider, model, account_id)
) WITHOUT ROWID;

CREATE TABLE subscription_quotas (
    id           TEXT PRIMARY KEY, -- UUIDv7; rows are upserted on (provider, window_label)
    provider     TEXT NOT NULL,
    label        TEXT NOT NULL,
    window_label TEXT NOT NULL DEFAULT '',
    used_percent REAL NOT NULL DEFAULT 0,
    reset_at     TEXT,
    source       TEXT NOT NULL DEFAULT 'probe',
    worker_id    TEXT NOT NULL DEFAULT '',
    updated_at   TEXT NOT NULL,
    UNIQUE(provider, window_label)
);
CREATE INDEX idx_sub_quotas_provider ON subscription_quotas(provider);

CREATE TABLE orchestrator_memory (
    id         TEXT PRIMARY KEY, -- UUIDv7; rows are upserted on (scope, mem_key)
    scope      TEXT NOT NULL, -- 'fleet' | 'session:<id>' | 'project:<id>'
    mem_key    TEXT NOT NULL,
    summary    TEXT NOT NULL,
    meta_json  TEXT NOT NULL DEFAULT '{}',
    updated_at TEXT NOT NULL,
    UNIQUE(scope, mem_key)
);
CREATE INDEX idx_orch_memory_scope ON orchestrator_memory(scope, updated_at DESC);

CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE audit_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at TEXT NOT NULL,
    actor      TEXT NOT NULL,
    source     TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL,
    worker_id  TEXT NOT NULL DEFAULT '',
    worker_sid TEXT NOT NULL DEFAULT '', -- sids as of the event, for display
    task_id    TEXT NOT NULL DEFAULT '',
    task_sid   TEXT NOT NULL DEFAULT '',
    message    TEXT NOT NULL DEFAULT '',
    meta_json  TEXT NOT NULL DEFAULT '',
    -- actor_kind and cause_json attribute the action (store.Cause).
    actor_kind TEXT NOT NULL DEFAULT '',
    cause_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_audit_log_time ON audit_log(created_at);
CREATE INDEX idx_audit_log_actor ON audit_log(actor, id);
CREATE INDEX idx_audit_log_worker ON audit_log(worker_id, id);
CREATE INDEX idx_audit_log_task ON audit_log(task_id, id);
CREATE INDEX idx_audit_log_action ON audit_log(action, id);

-- Fleet timeline: every task/chat status transition and every intervention, hold and
-- request, with its cause (PRD §5.8a). Feeds Actions, recent_events and agent notes.
-- Retention: everything for 90 days, then only human actions and failures for a year
-- (store.FleetEventKeepSQL); events of pinned or unfinished work are kept.
CREATE TABLE fleet_events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at   TEXT NOT NULL,
    kind         TEXT NOT NULL, -- status | action | hold | request | veto | notice | directive | pulse
    action       TEXT NOT NULL DEFAULT '',
    actor_kind   TEXT NOT NULL, -- user | orchestrator | agent | scheduler | system | unknown
    actor_source TEXT NOT NULL DEFAULT '',
    actor_id     TEXT NOT NULL DEFAULT '',
    confidence   TEXT NOT NULL DEFAULT '',
    request_id   TEXT NOT NULL DEFAULT '',
    command_id   TEXT NOT NULL DEFAULT '',
    hold_id      TEXT NOT NULL DEFAULT '',
    worker_id    TEXT NOT NULL DEFAULT '',
    task_id      TEXT NOT NULL DEFAULT '',
    chat_id      TEXT NOT NULL DEFAULT '',
    task_from_status TEXT NOT NULL DEFAULT '', -- protocol.TaskStatus (a task's status event)
    task_to_status   TEXT NOT NULL DEFAULT '',
    chat_from_status TEXT NOT NULL DEFAULT '', -- protocol.ChatStatus (a chat's status event)
    chat_to_status   TEXT NOT NULL DEFAULT '',
    summary      TEXT NOT NULL DEFAULT '',
    meta_json    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_fleet_events_time ON fleet_events(created_at);
CREATE INDEX idx_fleet_events_worker ON fleet_events(worker_id, id);
CREATE INDEX idx_fleet_events_task ON fleet_events(task_id, id);
CREATE INDEX idx_fleet_events_chat ON fleet_events(chat_id, id);
CREATE INDEX idx_fleet_events_actor ON fleet_events(actor_kind, id);

-- Holds: an intervention no agent asked for blocks automatic actions on its scope until
-- the user releases it.
CREATE TABLE holds (
    id            TEXT PRIMARY KEY,
    sid           TEXT NOT NULL UNIQUE, -- h…
    scope_kind    TEXT NOT NULL, -- session | machine | resource | issue
    worker_id     TEXT NOT NULL DEFAULT '',
    task_id       TEXT NOT NULL DEFAULT '',
    chat_id       TEXT NOT NULL DEFAULT '',
    issue_id     TEXT NOT NULL DEFAULT '',
    resource_json TEXT NOT NULL DEFAULT '', -- {"kind":"service","name":"nginx"} / {"kind":"port","port":80}
    summary       TEXT NOT NULL DEFAULT '',
    cause_json    TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    released_at   TEXT,
    released_by   TEXT NOT NULL DEFAULT '',
    release_note  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_holds_active ON holds(released_at, worker_id);

-- Open requests: an agent asked the user to do something on a machine.
CREATE TABLE user_requests (
    id            TEXT PRIMARY KEY,
    sid           TEXT NOT NULL UNIQUE, -- rq…
    chat_id       TEXT NOT NULL DEFAULT '',
    task_id       TEXT NOT NULL DEFAULT '',
    worker_id     TEXT NOT NULL DEFAULT '',
    resource_json TEXT NOT NULL DEFAULT '',
    description   TEXT NOT NULL,
    status        TEXT NOT NULL, -- open | done | declined | canceled
    created_at    TEXT NOT NULL,
    resolved_at   TEXT,
    resolved_by   TEXT NOT NULL DEFAULT '',
    resolution    TEXT NOT NULL DEFAULT '',
    command_id    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_user_requests_status ON user_requests(status, worker_id);

-- Questions: every question an agent asked the user, fleet-wide, until answered.
CREATE TABLE questions (
    id              TEXT PRIMARY KEY,
    sid             TEXT NOT NULL UNIQUE, -- q…
    chat_id         TEXT NOT NULL DEFAULT '',
    task_id         TEXT NOT NULL DEFAULT '',
    worker_id       TEXT NOT NULL DEFAULT '',
    agent           TEXT NOT NULL DEFAULT '',
    account_id      TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL, -- question | permission
    source          TEXT NOT NULL, -- ask_user | elicitation | prose | observed
    elicitation_id   TEXT NOT NULL DEFAULT '',
    hard_stop        INTEGER NOT NULL DEFAULT 0,
    hard_stop_reason TEXT NOT NULL DEFAULT '',
    prompt           TEXT NOT NULL,
    context         TEXT NOT NULL DEFAULT '',
    why_now         TEXT NOT NULL DEFAULT '',
    permission_json TEXT NOT NULL DEFAULT '',
    options_json    TEXT NOT NULL DEFAULT '',
    allow_text      INTEGER NOT NULL DEFAULT 0,
    recommendation  TEXT NOT NULL DEFAULT '', -- the recommended option id
    rationale       TEXT NOT NULL DEFAULT '',
    category        TEXT NOT NULL DEFAULT '',
    impact          TEXT NOT NULL DEFAULT '',
    reversibility   TEXT NOT NULL DEFAULT '',
    blocks_json     TEXT NOT NULL DEFAULT '',
    group_key       TEXT NOT NULL DEFAULT '',
    refs_json       TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL, -- open | answered | delegated | expired | canceled | dismissed
    blocked_since   TEXT NOT NULL,
    snoozed_until   TEXT,
    abandoned       INTEGER NOT NULL DEFAULT 0,
    ask_count       INTEGER NOT NULL DEFAULT 1,
    rejections      INTEGER NOT NULL DEFAULT 0,
    answer_json        TEXT NOT NULL DEFAULT '',
    delegation_json    TEXT NOT NULL DEFAULT '',
    thread_json        TEXT NOT NULL DEFAULT '',
    checkpoint_ref     TEXT NOT NULL DEFAULT '',
    checkpoint_sha     TEXT NOT NULL DEFAULT '',
    checkpoint_workdir TEXT NOT NULL DEFAULT '',
    -- delivered: 1 once the answer reached the agent (or nothing is left to deliver).
    delivered       INTEGER NOT NULL DEFAULT 0,
    created_at      TEXT NOT NULL,
    updated_at      TEXT NOT NULL,
    closed_at       TEXT
);
CREATE INDEX idx_questions_status ON questions(status, blocked_since);
CREATE INDEX idx_questions_chat ON questions(chat_id, status);

-- Side-conversation messages of a question.
CREATE TABLE question_messages (
    question_id TEXT NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL,
    role        TEXT NOT NULL, -- user | answerer | system
    text        TEXT NOT NULL,
    turn_id     TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    PRIMARY KEY (question_id, seq)
);

-- Under-specified ask_user calls sent back to the agent (question quality metrics).
CREATE TABLE question_rejects (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id    TEXT NOT NULL DEFAULT '',
    agent      TEXT NOT NULL DEFAULT '',
    missing    TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX idx_question_rejects_time ON question_rejects(created_at);

-- Reviews and delivery outcomes (SYR-H50YW): the user's review decision on finished work,
-- the delivery outcome (direct merge, PR/MR + merge, open PR/MR, keep branch), PR state
-- tracking and the Expedite flag, one row per session. Expedited queued tasks are placed first.
CREATE TABLE reviews (
    id                TEXT PRIMARY KEY,
    sid               TEXT NOT NULL UNIQUE, -- rv…
    task_id           TEXT NOT NULL DEFAULT '',
    chat_id           TEXT NOT NULL DEFAULT '',
    decision          TEXT NOT NULL DEFAULT '', -- '' | approved | changes_requested
    note              TEXT NOT NULL DEFAULT '',
    decided_by        TEXT NOT NULL DEFAULT '',
    decided_at        TEXT,
    -- Delivery outcome (SYR-H50YW): mode used, status ('' | delivered | pr_open | auto_merge |
    -- manual | conflict | closed | failed | offline), human message, merge method/SHA, PR info.
    delivery_mode     TEXT NOT NULL DEFAULT '',
    delivery_status   TEXT NOT NULL DEFAULT '',
    delivery_message  TEXT NOT NULL DEFAULT '',
    merge_method      TEXT NOT NULL DEFAULT '',
    merge_sha         TEXT NOT NULL DEFAULT '',
    pr_number         INTEGER NOT NULL DEFAULT 0,
    pr_url            TEXT NOT NULL DEFAULT '',
    pr_state          TEXT NOT NULL DEFAULT '', -- '' | open | merged | closed
    pr_checks         TEXT NOT NULL DEFAULT '', -- '' | none | pending | passed | failed
    pr_auto_merge     INTEGER NOT NULL DEFAULT 0,
    compare_url       TEXT NOT NULL DEFAULT '',
    pr_remote_url     TEXT NOT NULL DEFAULT '',
    pr_base           TEXT NOT NULL DEFAULT '',
    pr_last_comment_at TEXT,
    -- repo_prs_json: the other repos' PRs of a multi-repo issue ([]RepoPR).
    repo_prs_json     TEXT NOT NULL DEFAULT '[]',
    -- follow_up_task_id: the session that received requested changes ('' otherwise).
    follow_up_task_id TEXT NOT NULL DEFAULT '',
    expedite          INTEGER NOT NULL DEFAULT 0,
    expedited_at      TEXT,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_reviews_task ON reviews(task_id) WHERE task_id != '';
CREATE UNIQUE INDEX idx_reviews_chat ON reviews(chat_id) WHERE chat_id != '';

-- Every Review decision, for the decision timing (docs/design/factory.md, "Decision
-- timing"): how long work waited in Review before a person decided, and whether the
-- decision was the first on that work (subject: the issue, else the task a follow-up
-- session continues, else the task). round: 1 + the decisions on the subject before it.
-- decision: approved | changes_requested.
CREATE TABLE review_decisions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id      TEXT NOT NULL,
    issue_id     TEXT NOT NULL DEFAULT '',
    project_id   TEXT NOT NULL DEFAULT '',
    subject      TEXT NOT NULL,
    decision     TEXT NOT NULL,
    round        INTEGER NOT NULL,
    decided_by   TEXT NOT NULL DEFAULT '',
    available_at TEXT NOT NULL,
    decided_at   TEXT NOT NULL
);
CREATE INDEX idx_review_decisions_time ON review_decisions(decided_at);
CREATE INDEX idx_review_decisions_subject ON review_decisions(subject);

-- Persisted deduplication of PR/MR review comments already delivered to the agent.
CREATE TABLE review_seen_comments (
    task_id    TEXT NOT NULL,
    comment_id TEXT NOT NULL,
    seen_at    TEXT NOT NULL,
    PRIMARY KEY (task_id, comment_id)
) WITHOUT ROWID;

-- The Default project (ids.DefaultProjectID, sid ids.DefaultProjectSID) is seeded by
-- EnsureDefaultProject.

-- Override requests (break-glass): an orchestrator asks the user for a time-boxed
-- exception to a hold or machine policy rules. Approved ones are enforced until expires_at and
-- measured (use_count). Scope 'policy' lifts named machine policy rules (rules_json, a
-- JSON array of rule names).
CREATE TABLE override_requests (
    id               TEXT PRIMARY KEY,
    sid              TEXT NOT NULL UNIQUE, -- o…
    chat_id          TEXT NOT NULL DEFAULT '', -- the requesting orchestrator chat
    scope_kind       TEXT NOT NULL, -- hold | session | machine | policy
    worker_id        TEXT NOT NULL DEFAULT '',
    task_id          TEXT NOT NULL DEFAULT '',
    target_chat_id   TEXT NOT NULL DEFAULT '',
    hold_id          TEXT NOT NULL DEFAULT '',
    duration_seconds INTEGER NOT NULL,
    reason           TEXT NOT NULL,
    consequences     TEXT NOT NULL DEFAULT '',
    status           TEXT NOT NULL, -- pending | approved | denied | expired
    created_at       TEXT NOT NULL,
    decided_at       TEXT,
    decided_by       TEXT NOT NULL DEFAULT '',
    decision_note    TEXT NOT NULL DEFAULT '',
    approved_at      TEXT,
    expires_at       TEXT,
    ended_at         TEXT,
    use_count        INTEGER NOT NULL DEFAULT 0,
    first_used_at    TEXT,
    last_used_at     TEXT,
    rules_json       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_override_requests_status ON override_requests(status, expires_at);

-- Every time a machine policy rule keeps work off a machine, counted once per piece of
-- work and hour (SYR-ADQZX), for the weekly report of blocks and the overrides that
-- followed.
CREATE TABLE policy_blocks (
    hour         INTEGER NOT NULL, -- unix seconds of the hour
    worker_id    TEXT NOT NULL,
    rule         TEXT NOT NULL,    -- policy rule (max_sessions, quiet_hours, ...) or directive kind
    n            INTEGER NOT NULL, -- pieces of work blocked that hour
    last_subject TEXT NOT NULL DEFAULT '',
    last_message TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (hour, worker_id, rule)
) WITHOUT ROWID;

-- Policy directives (docs/design/autopilot.md): typed, timed, attributed policy.
-- Active means ended_at IS NULL and (until IS NULL or until is still ahead).
-- provider.disable is reserved for the next issue; this table stores it, the API does not.
CREATE TABLE directives (
    id          TEXT PRIMARY KEY,
    sid         TEXT NOT NULL UNIQUE, -- dr…
    kind        TEXT NOT NULL, -- machine.pause | machine.throttle | machine.drain | machine.guardrails | autopilot.pause | provider.disable
    target      TEXT NOT NULL, -- worker id (machine.*) or project id (autopilot.pause)
    params_json TEXT NOT NULL DEFAULT '{}',
    until       TEXT, -- expiry; NULL means until someone ends it
    provenance  TEXT NOT NULL, -- user | orchestrator | system
    actor       TEXT NOT NULL DEFAULT '',
    reason      TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    ended_at    TEXT,
    ended_by    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_directives_active ON directives(target, kind) WHERE ended_at IS NULL;
CREATE INDEX idx_directives_until ON directives(until) WHERE ended_at IS NULL AND until IS NOT NULL;

-- Orchestrator set_policy proposals held for the user when orchestrator_policy_writes is
-- confirm.
CREATE TABLE policy_proposals (
    id          TEXT PRIMARY KEY,
    sid         TEXT NOT NULL UNIQUE,
    chat_id     TEXT NOT NULL DEFAULT '',
    kind        TEXT NOT NULL,
    target      TEXT NOT NULL,
    until       TEXT,
    params_json TEXT NOT NULL DEFAULT '{}',
    reason      TEXT NOT NULL DEFAULT '',
    summary     TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'pending',
    actor_id    TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    decided_at  TEXT,
    decided_by  TEXT NOT NULL DEFAULT '',
    applied_id  TEXT NOT NULL DEFAULT '',
    CHECK (status IN ('pending', 'approved', 'denied'))
);
CREATE INDEX idx_policy_proposals_status ON policy_proposals(status, created_at);

-- Placement rules and the placement log (SYR-880CP). A rule prefers, requires or
-- avoids a machine or a machine class (a prefix of os/arch/RAM tier[/isolation]) for
-- a scope: all work, a project, a repo, a branch or a work key. Rules beat scores but
-- never policy: they act only among the machines the policy admits. Each has a
-- provenance (user, orchestrator, learned), its evidence and an optional expiry.
--
-- The log records every placement: the candidates with their scores, the machines
-- rejected and why, the choice and who made it.
CREATE TABLE placement_rules (
    id           TEXT PRIMARY KEY,
    scope_kind   TEXT NOT NULL,          -- any | project | repo | branch | work_key
    scope_value  TEXT NOT NULL DEFAULT '',
    effect       TEXT NOT NULL,          -- prefer | require | avoid
    target_kind  TEXT NOT NULL,          -- machine | class
    target       TEXT NOT NULL,
    provenance   TEXT NOT NULL,          -- user | orchestrator | learned
    evidence     TEXT NOT NULL DEFAULT '',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    expires_at   TEXT,
    ended_at     TEXT
);
CREATE INDEX idx_placement_rules_active ON placement_rules(ended_at, expires_at);

CREATE TABLE placement_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    at          TEXT NOT NULL,
    subject     TEXT NOT NULL,           -- task:<id> | issue:<id>
    work_key    TEXT NOT NULL DEFAULT '',
    decider     TEXT NOT NULL,           -- scheduler | orchestrator | user
    worker_id   TEXT NOT NULL DEFAULT '',
    detail_json TEXT NOT NULL
);
CREATE INDEX idx_placement_log_subject ON placement_log(subject, at);
CREATE INDEX idx_placement_log_at ON placement_log(at);

-- Vetoes awaiting the agent's acknowledgement (its next turn after delivery ending
-- normally); escalated when unacknowledged past the deadline.
CREATE TABLE vetoes (
    id                TEXT PRIMARY KEY,
    sid               TEXT NOT NULL UNIQUE, -- v…
    reason            TEXT NOT NULL,
    note              TEXT NOT NULL DEFAULT '',
    summary           TEXT NOT NULL DEFAULT '',
    worker_id         TEXT NOT NULL DEFAULT '',
    task_id           TEXT NOT NULL DEFAULT '',
    chat_id           TEXT NOT NULL DEFAULT '',
    fleet_event_id    INTEGER NOT NULL DEFAULT 0,
    created_at        TEXT NOT NULL,
    delivered_at      TEXT,
    delivered_chat_id TEXT NOT NULL DEFAULT '',
    delivered_turn_id TEXT NOT NULL DEFAULT '',
    acked_at          TEXT,
    acked_chat_id     TEXT NOT NULL DEFAULT '',
    escalated_at      TEXT,
    dismissed_at      TEXT,
    dismissed_by      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_vetoes_open ON vetoes(acked_at, dismissed_at);
CREATE INDEX idx_vetoes_event ON vetoes(fleet_event_id);

-- ---------------------------------------------------------------------------------
-- Device sign-in (SYR-W0P8B, SYR-V5JZB, SYR-A29CT). Self-contained block.
-- ---------------------------------------------------------------------------------

-- Devices: one revocable credential per signed-in browser, phone, CLI or MCP client.
-- Only the SHA-256 of the secret is stored. Expiry slides: a credential expires after
-- the configured idle period (settings device_idle_days) without use; expires_at is
-- last_used_at plus that period as of the last use.
CREATE TABLE devices (
    id              TEXT PRIMARY KEY,
    sid             TEXT NOT NULL UNIQUE, -- dv…
    name            TEXT NOT NULL,
    kind            TEXT NOT NULL, -- browser | phone | cli | mcp
    secret_hash     TEXT NOT NULL UNIQUE, -- hex SHA-256 of the bearer/cookie secret
    created_at      TEXT NOT NULL,
    created_by      TEXT NOT NULL DEFAULT '', -- how it was issued (pairing code sid, recovery key, device)
    last_used_at    TEXT NOT NULL,
    last_ip         TEXT NOT NULL DEFAULT '',
    last_user_agent TEXT NOT NULL DEFAULT '', -- short summary ("Chrome on macOS"), not the raw header
    expires_at      TEXT NOT NULL,
    revoked_at      TEXT
);
CREATE INDEX idx_devices_active ON devices(revoked_at, last_used_at);

-- Web Push subscriptions (SYR-Z15J6). One per browser or installed PWA, tied to the signed-in
-- device that made it: revoking the device drops its subscriptions. prefs_json holds the
-- device's notification choices (categories, quiet hours). A subscription the push service
-- answers 404/410 for is gone and is deleted.
CREATE TABLE push_subscriptions (
    endpoint        TEXT PRIMARY KEY,
    device_id       TEXT NOT NULL,
    p256dh          TEXT NOT NULL,
    auth            TEXT NOT NULL,
    prefs_json      TEXT NOT NULL DEFAULT '{}',
    user_agent      TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL,
    last_sent_at    TEXT,
    last_error      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_push_subscriptions_device ON push_subscriptions(device_id);

-- Pairing codes: single-use, short-lived XXXX-XXXX codes. purpose 'pair' signs in the
-- browser that redeems it (/pair/{code}); purpose 'login' is the CLI device-code flow:
-- a signed-in browser approves it and the CLI, polling with its own secret (poll_hash),
-- receives the new credential; purpose 'launch' signs in a browser on the hub's own
-- machine for `syre open` (short-lived, loopback only). Only hashes are stored.
CREATE TABLE pairing_codes (
    id          TEXT PRIMARY KEY,
    sid         TEXT NOT NULL UNIQUE, -- pc…
    purpose     TEXT NOT NULL, -- pair | login | launch (store.PairingPurpose*)
    code_hash   TEXT NOT NULL UNIQUE,
    poll_hash   TEXT NOT NULL DEFAULT '',
    kind        TEXT NOT NULL DEFAULT '', -- device kind a login code issues (cli | mcp)
    device_name TEXT NOT NULL DEFAULT '', -- the name a login code's device asked for
    created_by  TEXT NOT NULL DEFAULT '',
    created_ip  TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    approved_at TEXT,
    approved_by TEXT NOT NULL DEFAULT '',
    denied_at   TEXT,
    redeemed_at TEXT,
    device_id   TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX idx_pairing_codes_poll ON pairing_codes(poll_hash) WHERE poll_hash != '';
CREATE INDEX idx_pairing_codes_expires ON pairing_codes(expires_at);

-- Machine credentials and join codes (SYR-RK9YD). Each syred authenticates with its
-- own credential, bound to its machine (worker_id): it can only register as that
-- machine. Only a SHA-256 of each secret is stored. A credential is minted when a
-- machine joins with a code, or by the hub when it installs syred (local or SSH).
-- Rows stay after revocation for the record; removing the machine deletes them.
CREATE TABLE machine_credentials (
    id             TEXT PRIMARY KEY,
    sid            TEXT NOT NULL UNIQUE, -- mc…
    worker_id      TEXT NOT NULL,
    secret_hash    TEXT NOT NULL, -- hex SHA-256 of the 32-byte secret
    source         TEXT NOT NULL DEFAULT '', -- join | rotate | git (store.MachineCred*)
    created_at     TEXT NOT NULL,
    last_used_at   TEXT,
    revoked_at     TEXT,
    revoked_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_machine_credentials_worker ON machine_credentials(worker_id, revoked_at);

-- Short-lived, single-use codes a manual machine trades for its credential
-- (`syred join <hub> <code>`). Only a SHA-256 of the code is stored.
CREATE TABLE machine_join_codes (
    id         TEXT PRIMARY KEY,
    code_hash  TEXT NOT NULL UNIQUE,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at    TEXT,
    worker_id  TEXT NOT NULL DEFAULT '' -- the machine that joined with it
);
CREATE INDEX idx_machine_join_codes_expiry ON machine_join_codes(expires_at);

-- Fleet transfer channel keys and grants (SYR-DRQAZ, docs/design/transfer-channel.md).
-- transfer_keys holds each machine's daemon public key (from worker.hello); the private
-- key never leaves the machine. transfer_grants records every grant the hub signed:
-- one sender key (sender_key, a SHA256 fingerprint), one receiver, an expiry, spent at
-- most once (used_at). Removing a machine deletes its key and revokes its grants.
CREATE TABLE transfer_keys (
    worker_id      TEXT PRIMARY KEY,
    public_key     TEXT NOT NULL,
    fingerprint    TEXT NOT NULL,
    registered_at  TEXT NOT NULL,
    rotated_at     TEXT
);

CREATE TABLE transfer_grants (
    transfer_id    TEXT PRIMARY KEY,
    from_worker    TEXT NOT NULL,
    to_worker      TEXT NOT NULL,
    sender_key     TEXT NOT NULL,
    kind           TEXT NOT NULL,
    dest           TEXT NOT NULL,
    max_bytes      INTEGER NOT NULL,
    issued_at      TEXT NOT NULL,
    not_after      TEXT NOT NULL,
    used_at        TEXT,
    revoked_at     TEXT,
    revoked_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_transfer_grants_from ON transfer_grants(from_worker, used_at, revoked_at);
CREATE INDEX idx_transfer_grants_to ON transfer_grants(to_worker, used_at, revoked_at);
CREATE INDEX idx_transfer_grants_issued ON transfer_grants(issued_at);

CREATE TABLE subscriptions (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    provider TEXT NOT NULL,
    auth_type TEXT NOT NULL,
    encrypted_payload TEXT NOT NULL,
    expires_at TEXT,
    refresh_supported INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active',
    cooldown_until TEXT,
    cooldown_reason TEXT NOT NULL DEFAULT '',
    max_concurrent_slots INTEGER NOT NULL DEFAULT 2,
    active_slots INTEGER NOT NULL DEFAULT 0,
    -- position is the subscription's place in the person's order, lowest first: new work
    -- uses the first one that can take it, and moves down the list as each is used up.
    position INTEGER NOT NULL DEFAULT 0,
    -- default_model and default_effort are what work on the subscription runs with when
    -- nothing names a model ('' = the agent's own default).
    default_model TEXT NOT NULL DEFAULT '',
    default_effort TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    -- version counts writes of the row: every UPDATE of subscriptions adds one, and
    -- UpdateSubscription writes only over the version it read; encrypted_payload is
    -- sealed for id, so id never changes.
    version INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX idx_subscriptions_provider_status ON subscriptions(provider, status);

CREATE TABLE agent_profiles (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    content_hash TEXT NOT NULL,
    directives_md TEXT NOT NULL DEFAULT '',
    skills_json TEXT NOT NULL DEFAULT '[]',
    mcp_servers_json TEXT NOT NULL DEFAULT '{}',
    mcp_secrets_encrypted TEXT NOT NULL DEFAULT '',
    plugins_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE agent_setup_bindings (
    scope_type TEXT NOT NULL,
    scope_id TEXT NOT NULL,
    setup_mode TEXT NOT NULL DEFAULT '',
    profile_id TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (scope_type, scope_id)
);
