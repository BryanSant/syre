# Autopilot: token-efficient autonomous execution

Status: design, not built. Related: [work.md](work.md) (issues, leases, tracker sync),
[delivery.md](delivery.md) (review and delivery), [prd.md](../prd.md) §5.8c.

## Principles

Tokens are the expensive resource. Go (`syre`, `syred`) is a deterministic router and state
machine between models.

1. **State lives in Syre**, never in the Orchestrator's context: backlog, leases, attempts,
   policies, history.
2. **Pass by reference, return by digest.** Workers get a short packet and read files
   themselves. The Orchestrator gets a short digest; diffs and logs stay at the edge and are
   pulled only on request.
3. **Deterministic first, reasoning on exception.** Rules, timers, git, process lifecycle,
   verification and retries run in Go at zero token cost. The Orchestrator is woken for
   decomposition, judgment, ambiguity and translating natural language into policy.
4. **Push, never poll.** The Orchestrator learns about state changes from a pulse; polling loops
   are what the pulse replaces.
5. **One control plane.** The PWA, REST and MCP call the same service layer.
6. **Hub and spoke only.** No agent-to-agent channels. Hub↔daemon stays JSON over WebSocket:
   it costs no LLM tokens, so a binary protocol buys nothing worth the churn.

## Who does what

| Responsibility | Layer |
|---|---|
| Ready queue, DAG, leases, placement, timed policies, cooldowns | `syre` (Go) |
| Graceful stop with grace period, then kill and process-group cleanup | `syre` + `syred` |
| Checkout provisioning and cleanup, verification runs, self-repair loop | `syred` |
| State detection (exit, idle, prompts), log/diff/test compression, digests | `syred` |
| Decomposition into issues with acceptance and `blocked_by` | Orchestrator |
| Natural-language policy ("go easy on the Mac until 6") into directives | Orchestrator |
| Answering worker questions from project context; escalating the rest | Orchestrator |
| Implementation, local exploration, running tests | Worker agents |

## Dispatch packet (hub → daemon → worker)

The hub compiles a packet from the issue (target 150–300 tokens). The worker uses its own
file tools; nobody pastes files into prompts.

```yaml
issue: SYR-7QK3M
project: billing
repos:
  - {name: api, path: /work/.syre/checkouts/SYR-7QK3M/api, branch: feat/jwt-rotation}
  - {name: web, path: /work/.syre/checkouts/SYR-7QK3M/web, branch: feat/jwt-rotation}
objective: Rotate refresh tokens every 15m and retry once on 401 in the web client.
acceptance:
  - Rotate on /auth/refresh; invalidate the token family on reuse.
  - Web fetch wrapper retries once on 401.
contracts:
  - "SYR-7QK1A (done): POST /v2/auth/refresh returns {access_token, refresh_token, expires_in}"
verify: go test ./pkg/auth/rotate/...; api: .syre/pipeline.toml; web/test: npm --prefix web test
tools: issue_get, issue_check, issue_comment, issue_followup, ask_user
```

`contracts` come from the digests (`interface_digest`) of done issues this one is blocked by.

`verify` is what the gate runs when the agent's turn ends, in order: the issue's
`verify_cmd`, bare, then each repo's pipeline gate steps. The hub cannot read a repo's own
`.syre/pipeline.toml`, so such a repo is listed by the file's path; a repo with a pipeline
stored in the hub lists its gate steps as `repo/step: run`. The line is capped at 240
characters.

## Post-run digest (daemon → hub → Orchestrator)

When a run leaves `running`, `syred`'s extractor writes a digest (target 100–250 tokens).
Full diffs, logs and transcripts stay on the machine as artifacts.

```yaml
issue: SYR-7QK3M
attempt: 2
status: review            # review | awaiting_decision | failed
machine: bocabox (claude, opus)
duration_s: 412
git: {api: "2 files, +74 -9", web: "1 file, +28 -4"}
verify: {cmd: "api/test: go test ./pkg/auth/...; web/test: npm --prefix web test", exit: 0, passed: 41, failed: 0}
interface: "RefreshHandler rotates tokens; api/pkg/auth/handler.go"
followups: ["/v1/token still issues static refresh tokens"]
summary: Rotation with reuse detection and a single 401 retry; tests pass.
```

- **failed**: failure category (shared with chat engines: auth, usage_limit, rate_limit,
  timeout, oom, disk_full, missing_tool, verify, agent_error, canceled, lost), failing test names,
  and the last 30 ANSI-stripped stderr lines.
- **awaiting_decision**: the worker's question and the 20 lines before it. Permission elicitations are
  normalized to a short readable line (`permission: run <cmd>` / `permission: edit <file>`,
  raw tool JSON stripped, capped at ~120 chars); free-form questions keep their text.
- Test output is parsed for common runners (go test, jest/vitest, pytest, cargo, gradle,
  maven, dotnet); otherwise exit code plus tail.

**Artifacts** (`diff_stat`, `diff`, `stderr`, `log`, `transcript`, `file`) are fetched through
`inspect` with a line or byte cap, from the daemon (edge principle). Every Orchestrator-facing
payload is capped; `inspect_git_status`'s uncapped per-file diffs are replaced by `inspect`.

## Verification gate and self-repair

1. The worker finishes (one-shot exit 0, or a chat turn ends with the issue's acceptance
   items checked or the agent saying it's done).
2. `syred` runs the issue gate under the machine's resource envelope and one shared
   timeout (`internal/worker/pipeline`). Its steps, in order:
   - the issue's `verify_cmd`, when it has one (step `issue`): with exactly one binding it
     runs in that checkout; with several bindings, or with none, once in the issue workdir
     (`<workdir root>/.syre/checkouts/<issue sid>`);
   - then, for each bound repo by name, the gate steps of its pipeline (steps without
     `release = true`, ordered by `needs`; step `<repo>/<step>`), in that repo's checkout
     (`<workdir root>/.syre/checkouts/<issue sid>/<repo>`). The pipeline is the one the hub
     stores for the repo when it has one, else `.syre/pipeline.toml` as it is in the
     checkout's base commit ([factory.md](factory.md), "The pipeline file").

   The first failing step stops the gate. A pipeline that cannot be read (bad TOML, an
   unknown key, a cycle) fails the gate with the parser's error. With no `verify_cmd` and
   no pipeline there is no gate. The digest records the failing step's command, name
   (`verify.step`) and exit; passed and failed counts are summed across the steps that ran,
   and the failure tail is labelled with the step name. When the run changed `.syre/`, the
   digest lists the repos in `syre_changed`.
3. **Fail** and `attempt < retry_limit` (default 2): `syred` sends the compact failure tail
   back into the same agent session as the next prompt. No Orchestrator tokens.
4. **Fail**, retries exhausted: issue → `failed` (or `awaiting_decision` when `escalate_on_blocker`),
   digest pushed.
5. **Pass**: issue → `review`. A run that changed `.syre/` sets the issue's
   `syre_changed` and leaves an issue comment: only a person's Approve accepts it, and
   `optimistic_chaining` does not count it as a satisfied blocker until then. With
   `autonomy.cross_review` (issue, else project), the
   issue stays `running` (lease held) and the review domain opens a round
   ([review.md](review.md#cross-review)): a reviewer chat on the same machine, a different
   agent when one is available, else the same agent on another model, in its lowest-risk
   (read-only) mode. Its prompt carries the acceptance items, every changed file with its
   line counts and a capped diff from the hub's shadow repo (round 2 and later: what
   changed since the last verdict); it reads more with `issue_get view=diff|file`. It
   answers `APPROVE` or `CHANGES: …` and a Change Guide. Approval completes the run;
   changes go back to the author session as its next turn, and after `retry_limit` rounds
   the issue goes to `awaiting_decision`. Each verdict is an issue comment by
   `review:<agent>`. If the reviewer can't start or fails, the run completes without review.
   Rounds are rows, so a hub restart mid-review loses nothing. Then delivery proceeds per
   [delivery.md](delivery.md).

Each loop iteration is an *attempt* row: machine, account, agent, model, timings, exit,
failure category, verify result, tokens and cost where known. Attempts feed work profiles and
placement (PRD §5.4–5.6).

## Board pulse (hub → Orchestrator)

A pulse is pushed only on actionable transitions: a batch of completions, `awaiting_decision`,
retries exhausted, followups awaiting triage, a backlog item needing decomposition, a
directive expiring, the board going idle, a stalled session, a pipeline run that failed on a
repo's default branch (`pipeline_failed`, rendered `pipeline failed: api@1a2b3c4d5e6f build
(pl7qk3m)`; [factory.md](factory.md#pipeline-runs)). Routine progress is not a trigger.

```
[SYRE PULSE | autopilot on | 14:32]
Fleet: 4/5 up (mini-mac throttled max=1 until 18:00; win-desk paused until 18:00)
Board: 12 ready (5 dispatchable) · 4 running · 1 needs you (SYR-7QK9P) · 3 review
Trigger: SYR-7QK3M → review (unblocked SYR-7QK4B, SYR-7QK4C); 1 followup
```

- Transitions within a debounce window (default 20s) are batched into one pulse.
- Delivery reuses the fleet-event path: an idle Orchestrator chat gets a new turn; a busy one gets
  the pulse prepended to its next prompt. External MCP Orchestrators get an MCP notification and
  `pulse` as a resource.
- The pulse names issues; details come from `backlog` or `inspect`.

In the transcript a pulse is a `syre_note` chat event carrying the pulse's text and its
structured form (`pulse`), shown as a collapsed "Pulse" divider (a plain fleet-event note as
"Syre"), never as a user message: nobody typed it. A turn Syre starts this way has no
`user_message`; its note has `starts_turn` set, and that note is where the turn begins for
everything that follows turns (the stall clock, the saved transcript's blocks, the walk back
to a turn's start, the web's turn grouping; `AgentChatEvent.BeginsTurn`). A pulse that goes
with a user's prompt is a `syre_note` after that turn's `user_message`, without the mark. A
Syre-started turn never sets the chat's title.

A `fleet_exec` pulse (`exec_finished`, `exec_checkin`) goes to the chat that ran the command.
One with no originating chat (an external MCP or CLI caller ran it) reaches external MCP
subscribers and the fleet timeline only: it wakes no Orchestrator chat and is not prepended
to one's next prompt ([fleet-exec.md](fleet-exec.md)).

## Autopilot loop

**Play** (PWA toggle or "keep going until it's done") is per project or global. It's distinct
from **Pause everything**, which is the emergency control that also suspends running work.

1. **Ready queue** (Go, every scheduler pass): dispatchable issues in priority order, then
   age. Issues marked `needs_decomposition` or with no repo binding are batched into one
   pulse asking the Orchestrator to decompose them via `manage_work`.
2. **Dispatch** (Go): placement (eligibility, policy, directives, headroom, locality,
   subscriptions; PRD §5.5), lease, packet, checkouts, agent launch. By default
   (`autonomy.approval_mode: autonomous`), issue chats open in the most autonomous mode that
   still asks before commands (approval risk <= 2, e.g. `claude` `acceptEdits`, ACP engines'
   accept-edits mode), never "auto" or full access, and never above the machine's sandbox
   posture. Every command therefore reaches the worker's workdir guard, which auto-approves
   in-workdir reads, edits and non-destructive shell commands and escalates outside-workdir
   paths or destructive commands (`rm -rf` outside the workdir, `sudo`, `git push --force` to
   protected branches) to `awaiting_decision`. `codex` uses `full-auto` (`workspace-write` / `never`)
   because its OS sandbox already confines it to the workdir. Setting `autonomy.approval_mode: ask` on a project (or
   issue) keeps interactive approval prompting.
3. **Verify and self-repair** (`syred`), as above.
4. **Blockers**: worker questions go to the Orchestrator first when the project allows it
   (existing "let the Orchestrator decide" with receipts and the override window); destructive
   or genuinely ambiguous ones stay in Decisions for the human.
5. **Scope**: followups are triaged by the Orchestrator. With `expand_scope` on, in-scope ones
   become issues under the same epic; otherwise they're filed to backlog for the human.
6. **Done** when nothing is dispatchable, running or waiting in the project: final pulse,
   Play turns off.

## Placement, capacity and admission

Every path that puts work on a machine makes the same decision, implemented once in
`internal/controller/placement_gate.go`: an immediate dispatch (`DispatchTask`, as a PTY task
or as an agent chat), a queued task (`SchedulePending`), an issue run
(`scheduleDispatchableIssues`), and the Up next preview of issue runs (`/api/queue`).
The paths differ only in the work (its class, requirements, scopes, agent and account) and in
who asks; the rules are the same.

**The machines** (`placementFleet`): connected, online, not drained and not updating, not
paused or drained by a directive. Machines have **no slot count**: admission is load-only, so a
machine takes automatic work while its measured load and headroom (RAM, CPU, disk) allow it. A
user may optionally set an explicit cap via machine policy `max_sessions` (unless lifted by a
policy override) or a `machine.throttle` directive (`max_concurrency` 0 drops the machine).

**What counts as active work** (`slotUse`): every session working on the machine, whatever
started it. That is its PTY tasks (its heartbeat's active tasks and the tasks sent to it
since), its chat-backed automatic tasks that have not ended (the Orchestrator's one-shot work
run as an agent chat, issue runs) and the issues leased to it (one count with their run), the
agent chats a person opened while a turn runs, the agent sessions started outside Syre it
observes while they run or wait for input, any of these whose own turn is over while its
sub-agents still run, and the factory domains' work running there (pipeline runs). A session
idle at its prompt takes none, and neither does an Orchestrator chat (`fleet_tools`): the
control plane never takes a machine's room, its machine's policy never refuses it, and syred's
memory watchdog never sheds it. A subscription's run slots (`max_concurrent_slots`,
[subscriptions.md](subscriptions.md)) are a separate count. The fleet views show this
count as a machine's active sessions, and the fleet's as their sum.

**The gate** (`gate`), in order; the first refusal is the answer:

1. Holds (automatic work only): machine, resource (the work's text names it), task and chat holds.
2. The machine policy: role, in use (automatic work only), allowed work, quiet hours,
   optional `max_sessions`, load average, CPU and RAM reserves. The role sets the default
   work classes (a `serving` machine takes deploys only, and no override lifts that;
   [factory.md](factory.md), "Machine roles").
3. Optional explicit concurrency cap (when set by `machine.throttle` or `policy.max_sessions`):
   `at configured throttle limit`.
4. Admission (automatic work only, SYR-YQW8V): Syre Share 0% pauses the machine; shed
   cooldown; disk headroom (below survival reserve); the RAM hold band (headroom below the
   work's launch reserve); the load hold band (smoothed resource load at or above 70%,
   excluding display floors); launch pacing. There is no concurrency ceiling to discover: a
   shed starts the cooldown and throttles the machine to one session fewer than it ran
   (`throttleAfterShed`), and load and headroom decide from there. A machine whose policy
   sets `admission: limits` skips the RAM and load hold bands and the pacing: only its
   policy's limits, Syre Share, the disk floor and a shed's cooldown hold its work (light
   work the estimates would only keep waiting, such as the e2e suite's mock agent).

**Who asks.** Work is *automatic* unless a person started it: issue runs, the Orchestrator's
and agents' dispatches, and a queued task whose cause was not the user. A person's work (a
session, a terminal, a task they queued, a pipeline run they start) is held only by the
machine policy and an explicit concurrency cap, when the user set one:
holds and admission protect the user's machines from work nobody asked for just now. Pause
everything stops the scheduler outright, a person's queued tasks included; only a person
starting work by hand gets past it. Project caps (SYR-WZGZ6) hold automatic work only.

**Pinned work.** A dispatch that names a machine a hold or its policy refuses returns the
refusal instead of queuing: those end on the user's say. Any other refusal queues the task.

**Starting.** Placements are serialized (`DispatchTask` takes the scheduler's lock), so each
one sees the sessions the last one started. A start records the launch (pacing and the provisional
RAM reserve apply at once), counts on its machine for the rest of the pass, and counts the overrides
that let it through as used.

**Waiting.** A task or issue left waiting has its refusals written to the placement log when
they change (`inspect kind=placement`, "Why here?"); the Up next preview shows them as
`wait_detail`. The scheduler looks again when a refusal can end: at the earliest pace window or
cooldown end, on each heartbeat of a machine that refused waiting work (it asks the same gate),
when a task ends (a chat-backed one included), and when holds, overrides, directives or
policies change.

## Policy directives

Natural-language requests become *directives*: typed, timed, attributed policy entries
enforced by the scheduler and the daemon.

| Directive | Effect |
|---|---|
| `machine.pause(until)` | No new work; running work finishes or is suspended (choice) |
| `machine.throttle(max_concurrency, cpu_ceiling_pct, until)` | Caps; envelopes enforce CPU where the OS can |
| `machine.drain` | Finish running work, accept none |
| `provider.disable(agent or account, until, fallback)` | Skip it in placement; reroute preferring `fallback` |
| `autopilot.pause(project, until)` | Stop dispatching for the project |

- **Tighten vs loosen.** Directives that only restrict apply immediately when the Orchestrator
  sets them, attributed "user via Orchestrator", with a receipt and one-click undo. Anything that
  loosens operator policy (lifting caps or quiet hours) goes through
  `request_override` and user approval.
- **Setting** `orchestrator_policy_writes`: `tighten` (default), `confirm` (every change is an
  approval card), `none` (read-only).
- Expiry is a hub timer; nothing keeps a model awake to watch a clock.
- Usage-limit windows reported by daemons create automatic `provider.disable` directives until
  the reset time (provenance `system`).

## Orchestrator MCP surface

Target: about 10 tools with flat schemas (from 28 today). Old tools fold in as actions.

| Tool | Replaces / covers |
|---|---|
| `fleet_status(detail, machine?)` | `fleet_status`, `inspect_machine_facts`; summary groups by capability by default |
| `backlog(project?, parent?, issue_status?, task_status?, limit?)` | `list_tasks`, `get_taxonomy`; compact table |
| `manage_work(action, items[])` | create/update/cancel/requeue issues and DAG edges, `dispatch_task` (ad-hoc), `manage_taxonomy` |
| `control(scope, target?, action, grace_s?)` | pause/resume/stop/drain/suspend at issue, session, machine, project, fleet; `cancel_task`, `veto_task`, `suspend_session`, `resume_session`, `drain_machine`, `pause_everything`, `resume_everything` |
| `set_policy(target, directive, until?, constraints?)` | new; tighten vs loosen as above |
| `reply(target, message, resume?)` | `steer_task`, answering a worker's question |
| `inspect(target, kind, repo?, path?, max_lines?)` | `get_task_result`, artifacts, `recent_events`, `list_audit` |
| `ask_user`, `answer_question`, `request_override` | unchanged |
| `memory(action, ...)` | `save_memory`, `recall_memory` |

Settings, fan-out, narration and git inspection move to the UI or into these actions. External
`/mcp` gets the same surface. Schema size is budgeted (below).

### Scheduling surface

The scheduling capabilities (SYR-QGCRG) are actions on these tools, not tools of their own.
Each answers the same over the hub's MCP (Orchestrator chats, external `/mcp`) and over `syre mcp`,
which calls the REST twin.

| Capability | Orchestrator call | REST twin | Use it to |
|---|---|---|---|
| Fleet snapshot | `fleet_status detail=machines` (or `machine=`) | `GET /api/fleet`, `GET /api/workers/{id}/facts` | read headroom, current load per session, machine policy and facts before choosing a machine |
| Explain placement (dry run) | `manage_work action=explain`, items as for `dispatch` | `POST /api/placement/explain` | see where work would go and why (ranked machines, rejections, the rules that applied); nothing starts or is remembered |
| Why it went there | `inspect kind=placement target=<task or issue>` | `GET /api/issues/{id}/inspect?kind=placement` | read the latest placements of a task or issue and who decided |
| Profiles | `inspect kind=profile target=<task, issue or work key>` | `GET /api/work-profiles?target=` or `?work_key=` | see runs, success rate, duration and peak memory per machine class |
| Attempts | `inspect kind=attempts target=<task or issue>` | `GET /api/tasks/{id}/attempts`, `GET /api/issues/{id}/attempts` | read each run's machine, agent, outcome, failure category, cause and `prev_attempt_id`. An ad-hoc task's lineage is followed back through the tasks it was migrated from |
| Rules | `inspect kind=rules [target=<task, issue or work key>]` | `GET /api/placement/rules[?target=]` | read the active placement rules, all of them or only those covering a piece of work, with machine names |
| Pipeline runs | `inspect kind=pipeline target=<project, repo or run> [repo=]` | `GET /api/projects/{id}/pipeline-runs[?repo=]`, `GET /api/pipeline-runs/{id}` | list a project's or repo's recent runs at a commit, or read one run's steps and its failing step's digest (at most 250 tokens); see [factory.md](factory.md#pipeline-runs) |
| Turn snapshots | `inspect kind=snapshot target=<chat> [repo=]` | `GET /api/chats/{id}/snapshots` | a chat's turns: per turn and repo its state, files changed and lines, skipped files; read from the hub's shadow store ([snapshots.md](snapshots.md)) |
| Requeue | `manage_work action=requeue items=[{id}]` | `POST /api/issues/{id}/requeue`, `POST /api/tasks/{id}/requeue` | send an issue back to ready, or an ad-hoc task stranded on a machine that went away back to the queue. A task that ended, or that its connected machine still runs, is refused: stop it or migrate it |
| Migrate | `manage_work action=migrate items=[{id, machine, note}]` | `POST /api/tasks/{id}/migrate` | stop a task, move its branch and uncommitted work to `machine` and start it there with a handoff note (see transfer-channel.md, "Task migration"). `id` may be an issue (its latest task); the result is a compact summary |
| Break glass | `request_override(scope, target, duration_minutes, reason)` | `POST /api/overrides` | ask the user for a time-boxed exception: a hold lifted, or machine policy rules suspended (`scope=policy`, `rules`) |

Permissions:

- Policy stays read-only. `fleet_status` shows machine policy but nothing on the surface edits it,
  and `set_policy` only applies tightening directives (`orchestrator_policy_writes`, above). Nothing
  on the surface writes placement rules: the user writes them (UI, `POST /api/placement/rules`),
  and Syre learns them from migrations (SYR-KX2YR). The Orchestrator reads them with `kind=rules`.
- Loosening goes through `request_override`, and only the user can decide it: no MCP tool approves
  one, and MCP credentials can't reach the REST approve endpoint. `override_self_approve` (REST
  only) covers an Orchestrator chat's own requests. A request from external `/mcp` or `syre mcp` has
  no chat, so it always waits for the user. Its decision shows in `inspect kind=events`.
- Holds apply as they do to `control` and `reply`: an automatic requeue or migration is refused
  by a hold on the session, and a migration also by a hold on the destination machine. The user's
  own REST calls are not.

When to use which, for the Orchestrator's prompt (`orchestrator.SchedulingPrompt`) and the scheduler
skill (SYR-BPFVN):

- Trust the scheduler: dispatch without `machine`. Choose a machine yourself only after
  `fleet_status detail=machines` and `manage_work action=explain`.
- Read before acting: `kind=attempts` shows what already happened (Syre retries issues itself
  within `retry_limit`), `kind=profile` shows how the work behaves per class, `kind=placement`
  shows why it went where it did, and `kind=rules` shows what Syre is told to prefer.
- Failure categories: `oom`, `disk_full` and `timeout` mean a bigger machine (migrate, or let the
  retry pick a larger class); `missing_tool` a machine whose facts list the tool, else the user;
  `usage_limit` and `rate_limit` mean another account or agent; `auth`, `model` and
  `not_installed` mean the user (`ask_user`); `stalled` means Syre's stall ladder ended the
  attempt ([stall-handling.md](stall-handling.md)): retried once with what stalled it in the
  packet's `previous attempt:` line, then Decisions.
- A `stalled_session` pulse trigger wakes the Orchestrator once per quiet spell of automatic
  work (three unanswered notes, a declared deadline passed, or the cap on declared waiting):
  `reply` to steer, `control action=allow_wait minutes=N` to allow a longer wait, or `control
  action=stop`. With no move and no progress, the hub ends the attempt 30 minutes later.

### Scheduler skill

The long form is the scheduler skill (SYR-BPFVN),
[`internal/orchestrator/skills/syre-scheduler/SKILL.md`](../../internal/orchestrator/skills/syre-scheduler/SKILL.md):
reading the fleet snapshot, trusting or overriding the scheduler, a response per failure
category, migrating and requeuing, reading rules, and requesting overrides. It never tells the
agent to write rules: they are written by the user and learned by Syre (SYR-KX2YR).

- Delivery: the hub sends it in every orchestrator chat's `agent.chat.open` (`skills`), so the
  skill always matches the hub's tools. syred writes it into a folder it owns,
  `<state dir>/agent-plugins/syre/` (`.claude-plugin/plugin.json`, `skills/<name>/SKILL.md`),
  only when the content differs, and hands it to the agent per session: claude and copilot
  `--plugin-dir`, grok `_meta.pluginDirs` on `session/new`, codex
  `skills/extraRoots/set` on its app-server (claude, copilot and codex list it as
  `syre:syre-scheduler`, the others as `syre-scheduler`). cursor (its ACP mode ignores `--plugin-dir`) and agy
  (no per-session option) only read their user folders, so syred copies it to
  `~/.cursor/skills/` and `~/.gemini/config/skills/`, marked as managed; its description limits
  it to Syre Orchestrator. Uninstalling syred removes the folder and the marked copies.
- The split: on those agents the prompt carries `orchestrator.SchedulingSkillPrompt` (leave
  `machine` empty, load the skill before stepping in, policy and rules are the user's). Agents
  without skills and the API-key backend get `orchestrator.SchedulingPrompt`, the short form.
- The eval suite (SYR-5CG2N), `TestSchedulingEval` in `internal/controller/sched_eval_test.go`
  with the orchestrator and report in `internal/controller/schedtest`, opens a real orchestrator chat, installs
  the skill its open carried with `chat.InstallSkills` into `chat.SkillPluginDir`, and plays
  each scenario through the chat's relayed MCP server. The scripted orchestrator takes its
  responses from that installed SKILL.md (its failure category table), so changing the skill
  changes the scores. `SYRE_SCHED_EVAL_ORCHESTRATOR=claude` plays the same scenarios with a real
  agent instead (manual, off in CI); CI uploads the scored report (`sched-eval-report`).

## Token budgets as tests

Like ka's scenario budgets, CI asserts token counts (a fixed tokenizer approximation) for:
packet ≤ 300, digest ≤ 250, pulse ≤ 120, the full Orchestrator tool schema ≤ 3,000, and
`fleet_status` summary for a 20-machine fleet ≤ 400. Regressions fail the build.

## Deferred

- Batch leases (a daemon checks out an epic or chain and runs it offline).
- Optimistic chaining on by default.
- Preemption.
