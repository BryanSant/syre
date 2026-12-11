# Activity data: session activity, machine load, project narration (design)

Status: active (pre-alpha). Issues: SYR-NAYVC (activity), SYR-RJ8P7 (load), SYR-H5BXK
(narration), SYR-ZAY87 (shells and sub-agents), SYR-G8WA3 (vitals heartbeat, link liveness), SYR-WY5F2 (machine history retention), under the UI rebuild SYR-88NN9. This is the data layer only; the Work, Command
and Fleet views render it.

## Session activity

What each session is doing right now, as one of eight states:

| State | Meaning | Extra fields |
|---|---|---|
| `thinking` | the model reasons, or a turn waits on the model (prompt sent, a tool result returned) | `label` for engine notes ("codex is retrying") |
| `working` | a tool call is running | `tool` (name), `label` (the call's title, e.g. "Run: go test ./...") |
| `speaking` | the model streams its reply | `tokens_per_sec` (estimated: streamed characters / 4 over the last 2 s) |
| `asking` | waiting for the user: a permission prompt, a question, Syre's `ask_user` / `request_user_action` | `label` (the question) |
| `blocked` | can't continue on its own: suspended, paused by Pause everything | `label` |
| `queued` | accepted but not running: no machine yet, starting on one, the engine is launching | `label` |
| `done` | the turn or task ended normally (also: cancelled, the engine came up idle) | `label` ("Cancelled", "Ready") |
| `error` | the turn or task failed | `label` (the error) |

Every activity also carries `since` (when the state began), `at`, `source` and `coarse`,
and what runs beside the main loop (see [The ownership tree](#the-ownership-tree)):

| Field | Meaning |
|---|---|
| `nodes` | the session's ownership tree, at most 32 nodes, never one without its parent: `id` (the tool call, else `pid:<pid>:<start ms>`), `parent_id` (another node; absent: directly under the session's row), `kind` (subagent / agent / shell / server), `title`, `command` (redacted by the hub), `summary` (a shell's or server's readable line, ready from the hub), `state` (running / idle / thinking / working / speaking / asking / done / failed / killed), `label`, `agent` and `conversation_id` (a nested agent), `started_at` (absent when unknown), `since`, `ended_at`, `exit_code`, `tool_call_id`, `agent_task_id`, `agent_type`, `background`, `pid` + `proc_started_at`, `dangling`, `has_output`, `source` (agent / process / both) |
| `waiting` | the parent only waits on its sub-agents (every running tool call starts one) |

### The ownership tree

Every session's work nests under the agent that owns it (SYR-G96YR; agreed 2026-12-06).
syred decides it, deterministically (`internal/worker/ownership`); the hub and the web
render the tree they get and have no path that moves a node, least of all to the top.

- **A row is a root agent process**: an agent CLI the observe registry recognises
  (`ownership.AgentOf`: claude, codex, copilot, grok, agy, cursor-agent, muse, opencode,
  kiro-cli, pi) with no other
  agent process among its ancestors. One root process is one row for its whole life. Syre's
  own chats and tasks are rooted at the process Syre started.
- **The process tree is authoritative** (`ownership.Walk`): under the agent process, the
  first shell on each path is a `shell` node (its subtree is its own); a shell or process
  running an MCP or language server (`npx … @playwright/mcp`, `cmd /c npx ^"chrome-devtools-mcp^"`,
  `gopls`) is a `server` node; another agent CLI is an `agent` node with its own subtree
  under it; a direct child running the same agent is its helper and is looked through.
  Members of the agent's process group whose parent exited are shells too.
- **A process's conversations belong to its row** (`ownership.Rows`): the row is keyed
  (the hub's `external_id`) by the first conversation its process held; `/clear`,
  `/resume` and launch placeholders only change which conversation it shows. After
  `/clear` the row shows the new, empty conversation at once (status `ready`, a "New session" until its
  first prompt) and the old one detaches into its history; a conversation no live process holds is no row; a
  nested agent's conversation describes its `agent` node instead (title, state,
  `conversation_id`; its detail is that conversation). A row ends, once, when its process
  exits.
- **What a switch resets**: the row's title, summary, git summary and start belong to the
  conversation it shows. syred marks the report that first shows another conversation
  (`Reset`), and the hub replaces those fields with the new conversation's, even empty, and
  starts the row's age again (`store.ConversationSwitched`). A `ready` report also leaves
  no title, summary or git summary of an earlier conversation (an unprompted conversation
  has none: this covers a `/clear` while syred was down) but keeps the start, since a row
  reports `ready` every time until its first prompt (`store.ConversationUnused`). An open
  transcript is reset only in its own stream: the watch sends one `observed.events` with
  `reset` and the new conversation's first events numbered from 1, which replace the
  hub's cached transcript and the open tab's in one step. The row's report does not touch
  the transcript, since it is spooled and can land after those events.
- **In-process sub-agents attach through the agent's own parent link**: claude's Agent
  calls (`isAsync`/`async_launched` in the call's result means background, whatever the
  call asked; `meta.json` gives type, description, launch shape and `finished`;
  `parentAgentId` hangs a sub-agent's sub-agent under it), agy's `invoke_subagent`
  conversations, codex threads, copilot and grok sub-agents.
- **A process attaches to the deepest owner** (`ownership.Build`): a shell job the agent
  reported takes the process running its command; a shell directly under the agent nests
  under the sub-agent whose shell call is in flight (same command, else the call that
  started closest to it, within 2 s before to 15 s after: claude on Windows passes the
  command in an environment variable), else under the session.
- **Invariant**: a node whose parent is not in the tree is held back, and logged as an
  error once it has waited 5 s (`ownership.Holdback`), never sent at the top. So is a
  nested agent whose root agent has no row. `ownership.Check` is the invariant; a property
  test runs random machines (agents starting, nesting, `/clear`, resume, sub-agents with
  known and unknown parents, exits, pid reuse) against it, and two fixtures come from a
  real Windows claude and a real agy `/clear`.

Hub tasks dispatched under another task are linked by `parent_task_id`; the web hangs
them under their parent's row the same way (bringing the parent in when it isn't listed;
one whose parent is unknown is not shown). Observed sessions carry no parent link: a nested
agent is a node, never a session of its own.

`state` stays the parent loop's state, with one exception: a sub-agent waiting for the user
makes the whole session `asking`, its label naming the sub-agent ("Sub-agent “Docs for cache
flags” asks: Allow Write: docs/flags.md?").

### Readable now lines (`summary`)

`label` is the raw tool line ("Bash: cd /private/var/tmp/syre-live/… && python -m pytest
-q"); when tool calls run at once (three parallel Reads) the worker joins their labels with
` · `. For a `working` activity the hub adds `summary`, a short line made by
`internal/nowline` (the only summariser; the web app shows `summary` and keeps `label` as the
line's hover title, and the session view keeps the full call):

* labels of every engine: claude (`Run:`/`Read:`/`Edit:`/`Search:`/`Fetch:`/`Agent:`, PTY
  `Bash:`), codex (`Run:`, `Edit: a, b`, PTY `exec …`/`Edited …`/`M …`), ACP titles of grok,
  copilot, cursor-agent and agy/gemini (`ReadFile x`, `Shell …`, a command in backticks, the
  ACP kind with a free-form title), session-log tool names (`view`, `search_replace: …`,
  `StrReplace: …`) and hook reports;
* shell commands: `cd X &&`, env assignments and wrappers (`sudo`, `timeout`, `npx`, `uv run`,
  `bash -lc '…'`, `python -m`) are dropped; the most telling step wins (tests > build >
  installs > git commit/push > lint > running a program > search > read); test, build,
  install, lint and git commands are recognised for Go, JS/TS, Python, Rust, C/C++, JVM,
  .NET, Swift, Elixir, Ruby, PHP, Dart and system package managers;
* paths are shown relative to the session's checkout (task effective dir / workdir, chat
  cwd), else with `~` for the home directory.

Examples: `running tests`, `running tests in internal/store`, `editing wc.py`, `reading 3
files`, `searching for handleReview`, `installing deps`, `building`, `git commit`,
`fetching api.github.com`.

### Where it is derived

```
engine stream ─▶ chat.Manager.emitLocked ─▶ activity.Chat ─┐
PTY telemetry ─▶ Runner callbacks ─▶ activity.Tracker ─────┼▶ activity.Publisher ─▶ session.activity ─▶ hub
                                                           │   (debounce + rate limit)               │
hub: task status (queued/suspended/final), observed        │                                         ▼
     sessions (hooks, process scan), hub-side chat errors, ┴──────────────────────────▶ fleet.update kind "activity"
     pending ask_user questions                                                        + GET /api/fleet `activity`
```

* **Chats** (`internal/worker/activity/chat.go`): `activity.Chat` folds every normalized
  `AgentChatEvent` the manager emits, so every engine is handled the same way: thought deltas
  → thinking; tool call pending/running → working (the latest of the running calls);
  completed/failed with nothing else running → thinking; message deltas → speaking; a
  complete message → thinking; elicitation → asking until resolved; status `starting` →
  queued, `suspended` → blocked, `working` after the turn starts → thinking; `turn_end` →
  done (stop reason `error` → error); `EventError` → error.
* **PTY tasks** (`internal/worker/activity/task.go`): from the driver telemetry syred already
  collects (session log tail every ~600 ms, PTY lines) and the task status. Always `coarse`.
* **Hub** (`internal/controller/activity.go`): queued/assigned → queued, suspended → blocked
  ("Paused (Pause everything)" when Pause everything did it), final statuses → done/error,
  running with no worker report → thinking (coarse); observed sessions from hooks and process
  scans (coarse); errors and turn ends the hub generates for chats (lost connection); a pending
  `ask_user` question → asking with the question as label. The hub only accepts a worker's
  report for sessions that worker hosts, ignores reports older than what it has, and never
  revives a finished task.

### Shells, servers and sub-agents

**Processes come from the process table, not events** (`internal/worker/shells`). syred knows each
hosted session's agent process: chat engines (`chat.Manager.ProcessIDs`, every real engine's
session implements `ProcessID`) and PTY agent tasks (`Runner.SessionPIDs`; scratch terminals
are not agent sessions). Every second (`DefaultShellInterval`) it takes **one process-table
snapshot shared by every session**, none at all while nothing is hosted or dangling:

| OS | Process table | Command line | CPU (for busy) |
|---|---|---|---|
| Linux | `/proc/*/stat` (pid, ppid, pgrp, state, utime+stime, starttime + `btime`) | `/proc/<pid>/cmdline` | ✓ utime+stime |
| macOS | `sysctl kern.proc.all` (`x/sys/unix`), no process spawned | `sysctl kern.procargs2` | ✗ (needs cgo `proc_pid_rusage`): busy = has a child |
| Windows | one `NtQuerySystemInformation(SystemProcessInformation)` (pid, parent, image, start time, CPU, I/O for every process, no handle opened; `internal/worker/procs.ReadTable`) | `NtQueryInformationProcess(ProcessCommandLineInformation)` (needs a handle: unreadable processes show their image name) | ✓ from the table |
| other | not supported (no shells reported) | | |

Walking down from the agent (`ownership.Walk`, [The ownership tree](#the-ownership-tree)), the **first shell on each path** is a shell node (`sh`, `bash`,
`zsh`, `fish`, `dash`, `ksh`, `mksh`, `ash`, `csh`, `tcsh`, `nu`, `pwsh`, `powershell`,
`cmd`); shells nested in it belong to it; MCP and language servers are server nodes and agent CLIs agent nodes. Members of the agent's process group that lost
their parent count too, shell or not (`sleep 300 &` in a tool call: the shell exited, the
job runs on). A shell is **busy** when a non-shell process runs under it, or (Linux,
Windows) its tree used ≥ 5 % of the tick on the CPU. A child that started before its
"parent" is a stale parent link (Windows pid reuse) and is skipped. Each shell is
identified by pid + start time, so a reused pid is never mistaken for it.

**Dangling shells**: a shell that is no longer under the agent (the session ended, the agent
let go of it) but still runs keeps being tracked and reported for its session (`dangling:
true`) until it exits; then one last report with zero, and the session is forgotten. The
publisher doesn't prune a finished session while it has shells, and the hub keeps syred's
shells when it derives a state itself (a task's final status).

**Shells left running (SYR-DCEZV).** Killing someone's dev server on its own is
destructive, so what Syre does about shells a session left running when it ended (a
task finished, a chat turn ended) is a policy: Settings → Shells left running sets a
global mode and idle period (`shell_policy_mode`, `shell_policy_idle_minutes`, default
`remind` and 30 minutes) and a mode per project (`shell_policy_project:<id>`; a chat's
project is the repo its cwd is in). `GET/PUT /api/settings/shells`.

| Mode | What happens |
|---|---|
| Remind me (default) | After the session has been idle for the idle period with shells left, one Decisions item per session: "2 shells left running by *title*" with **Kill all**, **Ask agent to clean up** (only while the agent can still be asked) and **Keep running**, which snoozes it for a day (`POST /api/{tasks,chats}/{id}/shells/keep`). |
| Ask the agent | A minute after the session ended with shells left, Syre sends the agent one follow-up asking it to stop what it started (the same message as Fleet's Ask), once per set of shells, so an agent that says it still needs them isn't asked again. Not while the user is in control (a session hold); an ended task or a suspended session can't be asked. Shells still running after the idle period get the reminder. |
| Stop after idle | Shells of a session idle for the idle period are killed, audit-logged (`session.shell_kill`, "after 30 minutes idle (Stop after idle)", cause `shell_policy`) and on the timeline. Never when the task or chat is pinned with Keep or held: then it reminds, saying why. |

"Idle" is the session's (how long since it ended), not the shell's: a dev server's shell
always runs a command, so a per-shell idle measure would never fire for the shells this is
about. The hub checks every 30 seconds (`shellPolicyTick`, injectable clock). Reminders
reach browsers as fleet.update kind `shell_reminder` (`resolved: true` when gone) and are
listed at `GET /api/shells/reminders`; they go when the shells exit, the session runs
again, or the user acts. The state is in memory like the activity it watches: after a hub
restart syred re-reports the shells, the idle period starts again and snoozes are
forgotten.

Commands are cleaned for people (`shells.CleanCommand`): the script of `sh -c …` / `bash
-lc …` / `pwsh -Command …` / `pwsh -EncodedCommand …` (decoded) / `cmd /c …` (`^` escapes
removed), looked through `wsl.exe [-d distro] [-e | --] …` and up to four nested wrappers
(`cmd /c bash -lc …`, `bash -c "zsh -lc '…'"`; a nested script with an operator or a
variable stays as written), without claude's wrapper (`source …/shell-snapshots/…`,
`setopt`/`shopt`, its Git Bash `export TEMP=… TMP=…`, `eval '…' \< /dev/null` in a `( … )`
or `{ …; }` group, `pwd -P >| …`); capped at 300 characters. The worker sends the argv's
command as is (ownership matches a process to the agent's shell by it).

**A shell row's lines come ready from the hub** (`summarizeNodes`), so the browser only lays
them out. First every node's `command` is redacted with `shellint.Redact` (secret-named
`NAME=…` assignments and flags, `mysql -p…`, `docker login -p`, `curl -H "Authorization: …"`
and `-u user:…`, credentials and secret parameters in URLs, token-shaped values become `…`),
whatever sent it. Then a shell's or server's `summary` is set: the agent's description of it
(`title`), else, for a shell, `internal/nowline`'s summary when nowline recognises the
command (`nowline.CommandSummary`: tests, builds, installs, git … but not the `running
<word>` fallback); never equal to `command`, and absent when there is nothing to add. The
Work Pipeline and the background-jobs panel show `summary` with the command beneath it in
monospace, or, without a `summary`, the command alone as the row's title in monospace;
long commands are cut by CSS, the whole command in the hover (Work) or the job's details.

**The tree is inline** (`nodes`, at most 32): a frame
with 32 nodes is about 6 KB and changes at most a few times a second per session (below),
so a separate message wasn't worth a second store and ordering problem.

**Sub-agents come from the stream.** claude lines with `parent_tool_use_id` belong to the
sub-agent started by that Task/Agent tool call. The engine marks their events with
`AgentChatEvent.parent_tool_call_id`; the chat manager
feeds a sub-agent's text and thoughts only to the activity deriver (never the transcript),
while its tool calls stay in the transcript as before. `activity.Chat` keeps one state per
sub-agent, from its Task call (title = the Task's `description`, thinking) until the Task's
tool result: thought → thinking, text → speaking, tool call → working (label = the call),
permission prompt → asking. claude's own task events (`system` `task_started` /
`task_progress` / `task_updated` / `task_notification`, `task_type: local_agent`) become
`EventSubagent` (activity only): they confirm the title and say whether the sub-agent runs
in the **background** (`is_backgrounded`, Agent `run_in_background`). A background
sub-agent outlives its Task call (which returns at once) and the turn: it stays listed,
with claude's progress line as its label after the turn, until claude reports it done or
the claude process exits. Background *shells* have task events too; they are ignored (the
process tree counts them). A sub-agent's permission prompt is named ("Sub-agent “…” asks:
…") in the transcript, the Decisions item and the session's label. Codex and ACP agents
expose no sub-agent signal: they report none.

**Cleanup** (Fleet): `POST /api/tasks/{id}/shells/kill`, `POST /api/chats/{id}/shells/kill`
with `{"shells": [{"pid", "started_at"}]}` (no list: all its shells; a server only by name). The hub checks each process
is a node of the session's current tree (`pid` + `proc_started_at`) and sends `session.shell.kill` to the hosting
syred, which kills only processes it still attributes to that session with the same
start time, each with its whole tree (SIGTERM, SIGKILL after 2 s for survivors; Windows
TerminateProcess). `POST …/shells/ask` asks the agent instead: typed into a running PTY
task (steer), sent as a follow-up message to an idle chat, queued for a chat mid-turn and
sent when its turn ends; a finished task or a suspended session can't be asked (409). Both
are audited (`session.shell_kill`, `session.shell_ask`) and recorded in the fleet timeline.

### Reported jobs and the tree (SYR-G96YR, SYR-MVBMN)

`nodes` merges what the agent reports with the process tree (`ownership.Build`), so every agent gets the same
tree (the chat dock above the composer shows it, indented). syred matches a reported shell job to
the process running its command (same command line, or the
tracker's capped command a prefix of it, started no earlier than the call); a shell no
job claims is a node of its own (`source: process`), under the sub-agent whose shell call runs it; finished nodes stay ~15 s with their
result, then leave.

- **Managed sessions:** the chat's deriver reports its sub-agents as agent jobs (a
  sub-agent the agent also reports as a job is one row with the sub-agent's live state),
  and the publisher merges them with the processes and the jobs the chat reports, nesting each shell under the sub-agent whose call runs it (`activity.Chat.Calls`): a managed claude chat's background shells come from
  claude's own task events (`task_type: local_bash`: started with the command, ended by
  `task_updated` / `task_notification` with status, exit code from the summary and the
  output file; killed when claude exits), SYR-5N1G2. The publisher keeps the reported
  list apart and merges it again on every process update.
- **Observed claude sessions:** the transcript parser emits `job` events
  (`observe.ClaudeEvents`): a Bash call with `run_in_background` or an Agent/Task call
  starts one; the call's `toolUseResult` adds claude's id (`backgroundTaskId`, `agentId`)
  and the result text the output file; a `<task-notification>` ends it (status and exit
  code; "waiting on its own background work" doesn't), as does `TaskStop`. A foreground
  Bash call moved to the background mid-run becomes a job when its result names an output
  file. The observed session's agent process is a shell-tracker root (key `ext:<session
  id>`), so its shells count too; sub-agents' state comes from their own transcripts, read by the
  agent's `observe.SubagentReader` (claude: `<session>/subagents/agent-<id>.jsonl`, with
  `.meta.json` for type and `finished`; codex: the child thread's rollout; copilot: the
  session's events by agent id; grok: the child session; agy: the child conversation
  database). After a restart syred replays a live session it finds to rebuild the shells
  and sub-agents it was already running. syred
  sends the tree apart from the status (`worker.external_session.nodes`); the hub
  keeps them on the task's activity across status reports (sources hub, passive, hook
  keep the known detail). Kill names the session by `external_id`.
- **Detail on expand:** `GET /api/tasks/{id}/nodes/{node}` (an observed session) or
  `GET /api/chats/{id}/nodes/{node}` (a Syre chat) asks the worker (`session.node.detail`,
  by `external_id` or `chat_id`): a shell's last 16 KB of output (redacted, escapes
  stripped; only a file the agent's output rule allows, like claude's own
  `…/claude-*/…/tasks/<task id>.output`), or a sub-agent's prompt, type and latest 200
  steps. For a chat these come from the agent's transcript on disk, else from the live
  events syred buffered from the chat's stream (the latest 200 per sub-agent, 32
  sub-agents per chat). Each step's `seq` is its place in the whole run, so a cut tail
  keeps its numbers as it moves. syred answers within 15 s or not at all. The dock
  re-reads it every 3 s while the job runs.
- **Sub-agent tabs:** a sub-agent focused from the dock or the Work Pipeline opens as a tab
  in a strip under its session (Main, then one tab per sub-agent opened, each closable;
  `SubagentTabStrip`, state in `subagent-tabs.ts`), its live transcript the tab's panel,
  re-read every 2 s while it runs (a poll that changed no step repaints nothing). Each
  session keeps its own tabs, and a finished sub-agent's tab keeps its title. The strip is
  a tab list like the work tabs: the tablist owns only its tabs, the arrows, Home and End
  move between them, Delete closes one.

### Rate limiting

`activity.Publisher` (one per syred) publishes per session:

* **debounce 300 ms** for transient states (thinking, working, speaking): a tool that ends and
  the next one that starts 50 ms later never shows the "thinking" in between;
* states that matter to a human (asking, blocked, queued, done, error) go out as soon as the
  minimum interval allows;
* **at least 300 ms between publishes** of one session (≤ ~3/s), **max wait 1 s** (a stream of
  changes still shows about once a second), **output-rate-only updates at most once a second**;
* the latest activity always wins (a held-back change is replaced, never queued); a task's final
  state is flushed at once; the last state of each session is re-sent after a reconnect (the hub
  keeps activity in memory only). Activity goes through the outbound spool with the session as
  collapse key: after an outage the hub gets each session's latest state, not every tick
  ([spool.md](spool.md));
* **shell and sub-agent changes** are debounced like a transient state (out 300 ms after the
  change, within 1 s under a stream of changes): the poller hands each session's shells to
  `Publisher.SetShells`, which republishes the session's latest activity with them, so a count
  change reaches the browser within ~1.3 s of the process starting or exiting.

Token deltas never reach the hub as activity: a 2,000-update burst over 2 s publishes ≤ 10 times
(`TestPublisherBoundsAFlood`); 2,000 shell-count and sub-agent changes over 2 s also publish
≤ 10 times, ≥ 300 ms apart, the latest of both landing (`TestPublisherBoundsAShellAndSubagentFlood`).

### Per-agent fidelity

Verified live: claude (haiku) chat sessions. The rest follows from each engine's protocol
mapping (unit-tested with fake engines) and should be confirmed live when those agents are used.

| Agent (path) | thinking | working + label | speaking + tok/s | asking | blocked | queued | done / error | shells | sub-agents | Notes |
|---|---|---|---|---|---|---|---|---|---|---|
| claude chat (`-p` stream-json) | ✓ `thinking_delta`, and waiting on the model | ✓ `tool_use` (title from the input: "Run: …", "Edit: …") | ✓ `text_delta`, estimated rate | ✓ `can_use_tool` permission, `ask_user` (hub), `request_user_action` | ✓ suspend | ✓ engine start | ✓ `result` | ✓ process tree (incl. `run_in_background`) | ✓ `parent_tool_use_id` lines: thinking / working / speaking / asking + label, until the Task result; background sub-agents (task events, or an async launch in the Agent call's result) until done (verified live, claude 2.1.331; async launch: 2.1.332) | A tool shows once its input is complete (assistant line); while a long tool input streams (a big Write) the previous state stays. |
| codex chat (app-server) | ✓ reasoning summary deltas when codex sends them; otherwise waiting on the model | ✓ commandExecution / fileChange / mcpToolCall items | ✓ `item/agentMessage/delta` | ✓ exec/patch/permission approvals, `requestUserInput`, MCP elicitations, `ask_user` | ✓ | ✓ | ✓ `turn/completed`, errors | ✓ process tree (incl. background terminals) | ✗ no signal on the wire | |
| grok, agy, copilot, cursor chat (ACP) | ✓ `agent_thought_chunk` when the agent streams thoughts (agent-dependent); otherwise waiting on the model | ✓ `tool_call` / `tool_call_update` with status; label = the agent's title | ✓ `agent_message_chunk` | ✓ `session/request_permission`, `ask_user` (name or title match) | ✓ | ✓ | ✓ stop reason, errors | ✓ process tree | ✗ no signal in ACP | Tool names come from `_meta`; ask_user is also matched by title. |
| mock chat | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✗ (in-process) | ✓ prompt `subagents` | Prompt `activity` walks thinking → working → speaking → done with 1.2 s per state; `subagents` runs two sub-agents, one asks a permission; `ask`/`permission` → asking; suspend → blocked; `crash`/`fail auth` → error. |
| PTY tasks (all drivers) | coarse: after start, after a tool, on usage records | coarse: tool_call / file_edit telemetry (claude, grok, copilot, cursor session logs; codex/agy PTY lines) | ✗ (session logs hold whole messages) | coarse: trust/permission prompts in the PTY | ✓ suspend, Pause everything | ✓ (hub) | ✓ exit status | ✓ process tree (mock: `BG_SHELL=<secs>`) | ✗ | `coarse: true`, `source: session_log`. |
| Observed claude (hooks installed) | coarse: PostToolUse, prompt submit | coarse: PreToolUse with the tool and its command/file | ✗ | coarse: Notification | ✗ | ✗ | coarse: Stop → done | ✗ | ✗ | `syred hook-event` reads the hook JSON on stdin (session, cwd, tool). |
| Observed sessions without hooks | ✗ | coarse: process seen busy (no tool) | ✗ | ✗ | ✗ | ✗ | coarse: process gone → done | ✗ | ✗ | Process scan every 12 s; `source: passive`. |

**agy's run status.** agy keeps each conversation's run status in
`conversation_summaries.db` (`status`: `CASCADE_RUN_STATUS_` `IDLE`, `RUNNING`,
`CANCELING`, `BUSY`, `UNSPECIFIED`; `observe.agyRunStatus`) beside its title. That is how
syred sees a Ctrl-C, which ends the run without writing a step. agy writes the row lazily,
though: over 155 local conversations 19 rows lagged their steps (one by 322 steps over 35
minutes) and still said `IDLE`. So the summary's status sets a live conversation's
status only when its `step_count` covers every step the conversation's database holds;
otherwise the steps decide. `RUNNING`, `CANCELING` and `BUSY` are working, `IDLE` idle,
anything else tells nothing. `not_fully_idle` (background work still running after the
turn) is not read: the tree shows that work as jobs.

**grok 2.0's run file.** grok 2.0 (Grok Build) adds no message to a session's
conversation on a Ctrl-C: the cancelled turn's messages reach `session.sqlite` only when
the next prompt starts a run. Then the step it was in carries
`providerOptions.cursor.pendingToolCallStartedAtMs` (empty while it still thought, the
streamed text mid-reply, its calls and their "interrupted by the user" results mid-tool),
which ends that turn cancelled (`observe.cursorInterrupted`). What a Ctrl-C does at once
is delete `sessions/<id>/grok-started-run`, which grok writes when a run starts and
deletes when the run ends, finished or cancelled (grok 2.0.15, within a 0.2 s poll). So a
live grok 2.0 session publishes its status by that file (`observe.grokHostRunStatus`):
working while it exists, idle once it is gone.

**Recorded interrupts.** `internal/worker/observe/testdata/interrupt` holds a real
recording of a user interrupting each observed agent CLI, mid-reply and mid-tool, with
what each one writes (`docs/research/agent-cli-capabilities.md`, "Interrupts").
`TestRecordedInterruptsEndTheTurn` reads each through its source and wants the turn ended,
no tool call left open and the row idle; a daemon test wants an entry for every agent
syred observes.

### Inferred idle

An observed row's status comes from its conversation: the status the agent publishes
(`Session.Status`) wins, else the last status its records gave, else idle (`ready` before
any work), and done once its process is gone (`observedSessions.handle`). An agent whose
end of turn syred doesn't recognise (an interrupt its reader doesn't know yet) would leave
the row working until its next prompt or exit. On the hub, an idle row whose reply asked
the user something is `waiting_input` with `asking` activity while that question is open
in Decisions ([agent-chat.md](agent-chat.md), "Observed sessions").

Whether that can happen is a property of the agent's store, `observe.Store.Interrupts()`,
decided from its interrupt recordings (`observe/testdata/interrupt`;
`TestInterruptTraceMatchesTheRecordings` ties the two, and every store needs a recording):

- **`InterruptsRecorded`** (codex, grok 1.0, copilot, muse, pi, opencode, kiro): every
  recorded interrupt, while the model thinks, mid-reply or mid-tool, wrote the end of its
  turn. An open turn in their records is a turn still running, however long the model is
  silent: it ends only by its end in the records or by the process exiting. The net below
  never applies to them, so a model reasoning for many minutes with a quiet process is
  never mistaken for an interrupt.
- **`InterruptsUnrecorded`** (claude: Esc while thinking; grok 2.0: Ctrl-C; agy: Esc
  mid-tool): some interrupt writes nothing. Each of them publishes its status, which ends
  such a turn at once; the net covers a working status derived from their records alone.

A safety net catches that (`internal/worker/observed_idle.go`): the row goes idle once
its agent has clearly stopped working, which takes all three, held together for
`inferIdleQuiet` (10 minutes):

- **The records are quiet**: no new record and no change of the published status.
- **No live work in the row's tree** (the tree `tickJobs` just sent, from the shell
  tracker's `ownership.Walk`): no shell running a command in the foreground, no unfinished
  sub-agent (its progress goes to its own transcript), no nested agent CLI that isn't idle.
  Servers (MCP and language servers) never count, nor do shells the agent sent to the
  background (dev servers, watchers) or ones that outlived their place under it.
- **The agent's own processes are near idle at every observation**: under `inferIdleCPU`
  (5% of a core, the share the passive scan and the shell tracker already take for busy) in
  each of the shell tracker's ticks (`shells.Tracker.AgentUse`: the agent process and the
  helpers `Walk` looks through, not its shells, servers or nested agents). Unknown CPU never
  counts as idle.

A plain transcript timer would be wrong: a ten-minute build writes nothing to the
transcript but keeps its shell busy. A long model request is the hard case: the agent
waits on the network, as quiet on the CPU and in its records as an interrupted one at its
prompt, and nothing readable without elevation tells them apart (the provider connection
stays open, pooled, at the prompt too; per-connection traffic counters need elevation on
Windows and private APIs on macOS; process I/O counters miss sockets on macOS). Hence the
window: longer than a single model request runs. The window restarts at any observation
that shows work, so it counts from when the agent last did something, never from the last
record alone.

It is for a working status derived from the records that nothing ended, and never
overrides the agent's own word: a working status the agent published (`Session.Status`:
claude's `sessions/<pid>.json` busy or shell, agy's run status `RUNNING`/`BUSY`, grok 2.0's
`grok-started-run`, kiro's `session.json` `in_progress`; no source
sets one other than done any other way) blocks it, which also covers those agents' long
model requests. So does any tool call the records started and gave no result yet
(pending, running or no status, until completed or failed), whatever the tool: a shell,
an MCP tool, a sub-agent, a web fetch. It reads that from the normalized events every
reader emits, closing them all at a prompt or a turn end. A long MCP call whose server
waits on the network keeps the row working this way, whatever the CPU says. It never
fires either for a row not working (a published or recorded `awaiting_decision`
included), for a question the records left open (an elicitation), for a row whose process
the tracker doesn't find, or for anything but an observed row. When it fires it ends the turn as a real end does: a `turn_end` with stop
reason `inferred_idle` (`protocol.StopInferredIdle`) to the transcripts being viewed (and at
the end of a transcript read while it holds), then the row idle with its settlement; syred
logs it once at INFO with the agent, session and facts, since a firing means that agent's
interrupt handling has a hole. New records or a change of the published status hand the
row back to the records at once (the agent was only thinking slowly); a new title alone
does not. The net runs in the shell loop's tick (`Daemon.pollShells` →
`SessionDiscovery.InferObservedIdle`) under the discovery pass lock, taken only if free.

### Web store

`ActivityStore` (`web/src/core/state/activity.store.ts`): `byKey`, `byChat`, `byTask`,
`forChat(id)`, `forTask(id)`; newest report wins (a slow snapshot never reverts a live update).
`WorkStore.taskActivity(id)` / `chatActivity(id)` fall back to a coarse state from the task or
chat status, so every session has one.

## Machine load

One smoothed 0..1 score per machine with its dominant cause, computed by the hub from the
heartbeat metrics (`internal/capacity/load.go`):

| Component | Value (0..1) |
|---|---|
| `cpu` | max(CPU% / 100, load average / cores) |
| `mem` | memory pressure: used/total mapped from 30 % → 0 to 95 % → 1; swap in use above 80 % used adds half the swap share |
| `gpu` | GPU utilization / 100, where known (macOS `ioreg` IOAccelerator statistics, `nvidia-smi` on Linux) |
| `disk` | 1 when the root volume's free space is below the 5 GB survival reserve, the line the placement gate holds at ([autopilot.md](autopilot.md#placement-capacity-and-admission)); absent otherwise (free space above the reserve is not load) |

Raw score = the maximum component; `cause` = that component. The score is an EWMA with a 30 s
time constant (α = 1 − e^(−Δt/30 s) per heartbeat), so a 10 s spike stays light and a minute at
full load is heavy. A machine at the session limit its user set is marked `full: true` but its
load is not raised for it. **A machine whose RAM
or disk is exhausted, or that is cooling down after a shed, is shown heavy immediately.** That floor
is for display: admission's hold band weighs the smoothed score without it, since the gate checks
those conditions itself. Levels: **light < 0.4, medium 0.4–0.75, heavy > 0.75**.

Exposed as `Worker.load` (`score`, `raw`, `level`, `cause`, `components`, `full`, `updated_at`)
in worker updates and `GET /api/fleet`, and as `FleetStore.loadByWorker` (online workers only).

### Session load

Each attributed session in `WorkerMetrics.Load.Sessions` (`internal/worker/procs`) also carries a
hub-smoothed 0..1 load `score` and its dominant `cause` (`cpu` or `mem`). syred sends neither; the
hub sets them on every live heartbeat before it publishes the metrics, so worker updates and
`GET /api/fleet` never carry a session without them (`internal/capacity/load.go`,
`internal/controller/load.go`). A `score` of 0 is omitted on the wire.

- **Raw score**: the session's share of the machine,
  `max(cpu_percent / (cpu_cores * 100), rss_mb / mem_total_mb)` clamped to `0..1`, ties to `cpu`.
  Cores come from the machine's facts (its hello, then each facts report), memory from the
  heartbeat (the facts when it has none). A size the hub does not know leaves that part 0.
- **Smoothing**: asymmetric EWMA with the same fast attack (`4 s`, instant snap at `>= 0.85`) and a
  shorter `12 s` release (`SessionLoadTauDown`), so a session that finishes heavy work is light again
  within two or three samples instead of staying hot while idle. Time is the sample's own
  (`MachineLoad.at`, the machine's clock): a heartbeat that repeats a sample (the sampler runs every
  30 s on an idle machine, the heartbeat every 5 s) leaves the score alone, and a sample older than
  the last one (the clock was set back) starts the score over from that sample.
- **State**: per machine and session, kept only for the sessions of the machine's latest sample and
  dropped when the machine disconnects, so a session that returns starts from its raw score.
- **Work Pipeline**: the Fleet section's machine rows show host `Worker.load`; each session row's
  fill is its own `SessionLoad.score`, and its hover text ends with the machine it runs on and its
  CPU and memory ("… · on desk · 24% CPU · 1.5 GB", CPU as a share of the machine, in cores when
  the core count is unknown). A session with no
  processes in the sample is light (0); a row on a machine that is offline or has sent no load
  sample has no load data. Its sub-agent and shell rows share the session's fill.

### Vitals heartbeat (SYR-G8WA3)

syred's heartbeat carries only vitals it can read without a subprocess, in well under a
millisecond (`internal/worker/vitals_<os>.go`; `BenchmarkVitalsSample`):

| OS | CPU % | Load average | Memory / swap |
|---|---|---|---|
| Linux | busy share of `/proc/stat` jiffies since the previous sample | `/proc/loadavg` | `/proc/meminfo` (used = total − available; swap total − free) |
| macOS | load average / cores (a per-tick CPU % needs `host_statistics`, i.e. cgo) | `sysctl vm.loadavg` | `sysctl`: app (internal − purgeable) + wired pages + `vm.compressor_bytes_used`, which tracks the old `vm_stat` active + wired + compressor figure within ~1 %; `vm.swapusage` |
| Windows | `GetSystemTimes` busy share since the previous sample | none | `GlobalMemoryStatusEx` (page file beyond RAM as swap) |

No process count. While sessions run (a PTY task or an agent chat turn) a heartbeat goes out
every 10 s: it feeds load and doubles as liveness. When idle, syred sends one whenever the
link has been quiet for 15 s (the liveness keepalive, below), and at least every minute.
Out of the heartbeat:

* **GPU %** (`ioreg` on macOS, `nvidia-smi` on Linux) is read for every heartbeat only while
  sessions run, otherwise every 5 minutes; the last reading rides along in between.
* **Listening ports** (`lsof` / `ss`) come in `worker.ports`: every 5 minutes, and as the reply
  to `worker.ports.request` when a machine's Details opens (`GET /api/workers/{id}/ports`,
  falling back to the last list the machine sent, `fresh: false`).
* **Disk free** is a machine fact (refreshed every 5 minutes).

### Link liveness (SYR-G8WA3)

`internal/linkwatch`, on every transport (outbound, ssh, local):

* Each side notes when it last sent and received anything. A side that has **sent nothing for
  15 s** sends a keepalive (the hub a WebSocket ping, syred a vitals heartbeat); regular
  traffic suppresses them. A side that has **received nothing for 45 s** (data, ping or pong)
  calls the link dead, checked every 3 s. syred redials (outbound) or waits for the hub to
  attach again (ssh/local); the hub drops the connection and **marks the machine offline at
  once**. Its tasks are left alone for the rest of `StaleWorkerTimeout` (150 s): sessions live
  in the daemon and are re-adopted from `worker.hello`; if it has not come back by then, the
  orphan policies apply as before. Nothing syred produces meanwhile is lost: transcripts,
  task events, statuses, usage, reports and vitals are spooled to disk and replayed in order on
  the next connection, and the hub applies each record once ([spool.md](spool.md)).
* **Hub wake grace**: when the hub itself wakes from sleep (a clock jump past 30 s), the
  stale-machine reaper, lost-task checks and dead-link orphan policies wait 2 minutes, or until
  each machine that was linked re-attaches, before treating anything as lost; override expiry
  and veto escalation still run on time. Fleet shows those machines as "reconnecting after
  sleep…" ([spool.md](spool.md#hub-wake-grace)).
* **Wake and network changes**: a watcher ticks every 5 s; a tick more than 10 s late by the
  wall or the monotonic clock (the machine slept) or a change in the machine's routable
  addresses (IPv4, and IPv6 /64 prefixes so privacy-address rotation does not count) drops the
  link and redials at once with the backoff reset. syred does this for its outbound link,
  the hub for its ssh/local attach loops.
* Backoff 1 → 2 → 4 → 8 → 16 → 30 s (cap) with up to 25 % jitter, forever; reset after a link
  that lasted more than 10 s. Removed (4001) uninstalls syred (service, key grant, and hooks if it was the account's
  last syred) and stops it; no credential exits; a revoked
  credential retries at the cap, re-reading the saved one.
* Logs: the first failure of an outage, then at most one "still disconnected after …: N
  attempts, last error: …" a minute, then one "reconnected to the hub after …" line.
* `syred status` shows the link: state (connected, disconnected, waiting for the hub),
  transport, since when, the last error and the next attempt, and the outbound spool: size,
  records not yet acknowledged, oldest unsent record, replay progress, `SPOOL FULL`. The running daemon keeps
  `<state dir>/run/<worker id>.link.json` (0600) current and `status` reads it (a file rather
  than a socket query: outbound daemons have no socket, and a stopped daemon's last state is
  still shown, marked not running).

### Machine history and retention (SYR-WY5F2)

For the Fleet load strips (12h / 24h / 3d / 1w) and future vitals views the hub keeps every
machine's vitals and load in three tiers (`internal/controller/load_history.go`,
`internal/store/sqlite/vitals.go`):

| Tier | Table | Resolution | Kept |
|---|---|---|---|
| raw | `machine_vitals` | one row per 15 s bucket: the mean of its heartbeats (CPU %, load average, memory and swap MB, memory total, GPU % when any heartbeat had it), mean and max smoothed load, cause at the max, sample count `n` | 12 hours |
| hourly | `machine_vitals_rollup` (period 3600) | min / sample-weighted mean / max per metric, cause at the load max, `n` | 30 days |
| daily | `machine_vitals_rollup` (period 86400, UTC days) | the same, from the hourly rows | 365 days |

That bounds a machine at ~2.9k raw + 720 hourly + 365 daily rows, however old it is.

* **Writes**: each heartbeat folds into the machine's current 15 s bucket in memory; finished
  buckets are written once a minute in one transaction, and hub shutdown writes the
  in-progress ones. The upsert merges into an existing row by sample count, so a bucket split
  by a restart stays correct; samples of machines removed meanwhile are dropped.
* **Roll-ups** run on the hub once an hour and once at start (catching up after downtime): one
  transaction recomputes the hourly row of every complete hour still in the raw tier, the
  daily row of every complete day those hours touch, then deletes raw rows before the hour
  12 h back, hourly rows past 30 days and daily rows past 365 days. Rows are recomputed from
  the finer tier (`INSERT OR REPLACE`), never incremented, and raw rows go on an hour
  boundary (the oldest raw hour is always complete), so a re-run, a late run or a gap never
  double-counts. Removing a machine deletes its rows (`DeleteWorker`, plus `ON DELETE CASCADE`).
* **Endpoint**: `GET /api/fleet/load?range=12h|24h|3d|1w&points=N` (browser auth; default
  `12h`, 48 points; `points` clamped to 12..336; an unknown range or non-integer points is 400).
  12h reads the raw tier; 24h, 3d and 1w read hourly roll-ups (hours still in the raw tier,
  including those not rolled up yet, are summed from raw).

```json
{"range":"12h","start":"2026-01-01T22:15:00Z","end":"2026-01-02T10:15:00Z","step_seconds":900,
 "tier":"raw","retention":"Machine history keeps every sample for 12 hours, …",
 "workers":[{"worker_id":"…","samples":[{"score":0.41,"max":0.62,"cause":"cpu"},null,…]}]}
```

`step_seconds` is range / points rounded up to a multiple of the tier's resolution (15 s raw,
one hour hourly), so the hub may return **fewer points than asked**: 24h gives 24, 3d at 48
gives 36 (2 h steps), 1w at 48 gives 42 (4 h steps). `end` is the end of the step-aligned
(unix epoch) bucket holding the current 15 s / hour, so points stay put between polls, and
`start` = `end` − points × step. Every machine's `samples` has the same length, oldest first;
each aggregates the buckets starting in it (`score` = sample-weighted mean load, `max` = the
highest load, `cause` = the cause at it, 3 decimals) or is `null` with no data (offline, or
before history began). Buckets not yet written are included, so a live machine's last point is
never empty. Every known machine is listed (in `ListWorkers` order), even with all nulls. The
Fleet strips draw as many cells as the response has points; the retention sentence is the
tooltip of the "Load over the last" label and is repeated in Settings → Machine history.

## Project narration

* **Orchestrator**: project headlines and task `now` lines are set in the UI or automatically
  from facts; `manage_work` (`action: dispatch`) takes a short `title`.
* **Facts**: tasks record a `issue_id` detected in their title or prompt; the hub resolves its
  title with `ka show` in the background (`issue_title`).
* **Fallbacks** (`web/src/core/state/activity-logic.ts`), so nothing is blank:
  * task title: `title` → issue id + title → the prompt's first line → agent + sid;
  * task now: orchestrator `narration` → the live line (tool label while working, the question
    while asking, the error) → the task title;
  * chat now: the live line → chat title → "<agent> chat";
  * project headline: orchestrator `headline` → "Decisions: …" / "Working on …" (the most
    pressing item, issue title preferred) → counts ("2 queued · 3 done") → project name.
* **Grouping** (`WorkStore.projectGroups`): tasks by `project_id`; tasks in the default project,
  observed sessions and chats are placed by their directory when it falls under a project's repo
  on the same machine (longest match); everything else is under **Other work**. Scratch
  terminals, shells and the orchestrator chat itself are not work items. Each group has counts
  `running` / `queued` / `awaiting_decision` / `blocked` / `done` (+ `failed`): the bucket comes from the
  activity (asking → needs you, blocked, queued, done/error → done, else running), and a final
  task status always counts as done. Groups needing the user come first; Other work is last.

## How the views show it

The signed-off design (SYR-K2GAD) renders all three with one **spinner**
(`web/src/shared/ActivitySpinner.tsx`, logic in `spinner-logic.ts`): the avatar
fill is load (a slowly drifting gradient, light blue/teal → amber → red, heavy drifts
faster): the machine's, except on a Queue session row, where it is the session's own
("Session load" above). The ring around it is the activity. On a Work
Pipeline session row the agent's mark sits inside the load circle (with a focused activity
tooltip that names the machine it runs on); a machine's OS mark is in the load avatar of its
row in the pipeline's Fleet section.

| Ring state | Comes from | Ring |
|---|---|---|
| thinking | `thinking` | pink ripple at a steady 1 s (the speaking ring in pink) |
| working | `working` | two blue comets orbiting clockwise (the only orbiting ring) |
| speaking | `speaking` | mint ripple, faster with `tokens_per_sec` (1.5 s → 0.5 s at 80 tok/s) |
| asking | `asking` | solid amber, "?" badge |
| held | `blocked`, or the control label HELD / SUSPENDED | dashed blue, pause badge |
| you | control label YOU (Take control) | solid blue, "›" badge |
| queued | `queued` | hollow avatar, dotted ring |
| done | `done` | grey ring, green check, neutral avatar |
| error | `error` | red, "!" badge |
| waiting | `working` with `waiting` (the parent only waits on sub-agents) | plain grey ring; the sub-agent dots carry the motion |

Shells and sub-agents ride on the same spinner (SYR-ZAY87): a **shell badge** `❯N` at the
avatar's bottom-left (its outline pulses while any shell is busy, still when idle), and up to
**four sub-agent dots orbiting the ring** (one turn per 9 s) in their own state colours
(violet breathing = thinking, white blinking = working, green = speaking, amber = asking),
"+N" top-right beyond four. Any sub-agent asking turns the whole ring amber with the "?"
badge. Counts appear only when non-zero; the hover text adds them ("desk · medium 55% · cpu —
thinking · 2 agents · 3 shells (2 busy)"). Fleet session cards spell it out: chips
"❯ 3 shells · 2 busy" / "◉ 2 agents" ("❯ 2 shells left running" after the end), a row per
shell (command, how long it has run a command or "idle", **Ask to stop** / **Kill** with a
confirmation) and per sub-agent (state dot, title · label, age), and **Clean up all** /
**Ask the agent to clean up** with two or more shells. A finished session with shells still
running keeps its card (and its Work line) until they exit. Work's Queue lines
use the compact badges and mention the counts ("2 agents · 3 shells", "done 3m ago · 1
shell left running"). Under a row, everything the session owns renders with the one
recursive row (`views/work/PipelineRail.tsx`, `PipelineChildLine`), slightly smaller and
indented, behind a chevron before the row: sub-agents, nested agents, shells and servers
by the tree, and hub tasks dispatched under it (`pipeline-logic.ts`: `nodeLines`,
`nestTasks`), grouped under Sub-agents, Tasks, Shells and Servers headings
(`childSections`). Every row with children starts collapsed; while it is, its second line
is the recursive count of what hangs under it ("1 agent · 2 shells · 2 servers",
`lineSubtitle`), unless the orchestrator wrote the line or the session stalled. A shell
shows a shell mark that breathes while it runs a command, a server a bolt; a sub-agent's
ring orbits its own sub-agents and carries its shells' badge. How long a line has run
sits right-aligned at the end of the row, apart from its narration. Children fade in and
out as a row opens and closes, the rows below gliding (`createFlip` over `shownLineKeys`).
A row sits under its machine, under its project, with its children. No age is shown from an unknown start
(`epochMs`: Go's zero time is unknown).

Observed sessions (`coarse` and started outside Syre) draw the ring at half strength. A
second machine peeks out behind the first (the component supports it; no task reports a
second machine yet). The hover tooltip and the accessible name say the activity word, the
machine(s), load % and cause; every caller also shows a text label, never colour alone.
`prefers-reduced-motion` stops all animation (static rings and fills; no orbit, no pulse, no blink). Fleet rows put the
agent's mark in the centre instead of initials, since the row is the machine.

Used in Work's Work Pipeline (`views/work/pipeline-logic.ts`). The pane has Pause and Stop
(icons, each asks first) beside its title, then one strip of 24-hour counts for all the work
(Needs you, Active, Queued, Idle, Done), then two sections under the same small-caps band
header: **Projects**, which scrolls and takes all the spare height, and **Fleet**, pinned
to the panel's foot.

Projects is one hierarchy: project > agent row. A project is listed once, with its name,
its task count and the orchestrator headline marked ✦; under it, with no machine between,
its in-flight lines (in the order `buildStory` gives them, whatever machine each runs on)
and done lines fading out over 5 minutes, then "N dormant · idle over a day", collapsed:
its open sessions idle for 24 hours or longer with nothing running under them, on any
machine (out of the Idle count; one opens the line while it is the open session, and
leaves it the moment it does anything; the rule reads only the time of its last activity,
so a restart changes nothing); then the project's queue, collapsed. External Agents holds
observed sessions. A row does not print its machine: its spinner's tooltip names it.

Fleet (`PipelineFleet.tsx`; shown while the fleet has a machine) has no avatar of its own.
Its first row, "Total Load", reads like a project's: the name in bold, the fleet's load
percent right after it in the load's colour (left out when the fleet has no load), and at
the right the tasks running across the fleet (`fleetCapacity().active_sessions`: "1 task",
"3 tasks", "0 tasks"). Under it are the fleet's meters (`fleetMeters`: every online machine
added up, the compact meters of the Fleet header, whose card opens upward; left out while no
machine has reported any). Under them are at most four machines, then "N more", a link to the
Fleet view, when the fleet has more. Which four (`rankFleetMachines`): online machines
before the others, then the most loaded first, then by name and id. Load compares in whole
percent, what the row shows, so a score that moves by less swaps no rows; a machine with
no score comes after the ones with one. A machine that becomes the most loaded is the first
row, whether or not it was one of the four. Rows that change rank glide to their place
(`createFlip`), and a row that enters or leaves the four grows in or shrinks out
(`PresenceList`): none jumps.

A machine's row (`formatMachineSubtitle`) is a link to the Fleet view: a 30 px load avatar
with the machine's OS mark in it (a monitor for an OS without a mark), its name, under the
name one line in the load's colour, and at the right the number of tasks running on it
(`countWorkerSlots`; nothing for none). The line is the load level and percent and the free
memory ("light 18% · 12 GiB free"; "76% CPU free" when the machine reports no memory total;
"online" in muted text without a load score). A machine taking no new work says why first
("drained · light 18% · …"): drained, the admission state (`admissionWord`), or the kind of
policy rule refusing (`policyRefusalWord`, the words of Fleet's badge); without a load score
that line is amber for a hold the hub or the policy set and muted for one the user set
(drained, paused). A machine that is not online shows no load or memory, whatever its last
heartbeat said: "offline", "starting" or "reconnecting" (the hub just woke from sleep), with
a flat grey avatar. The row's tooltip has the machine's name, load level, active sessions,
free memory and free CPU (normalized over all cores). The Fleet view is the one arranged by
machine, with every machine and its own meters.

The spinner and the load avatar are also used in
Fleet's machine rows and session cards, Observe tile headers, Plan cards, the session strip,
the phone inbox and fleet.
