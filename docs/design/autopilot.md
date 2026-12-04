# Autopilot: token-efficient autonomous execution

Status: design, not built. Related: [work.md](work.md) (tickets, leases, tracker sync),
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
| Worktree provisioning and cleanup, verification runs, self-repair loop | `syred` |
| State detection (exit, idle, prompts), log/diff/test compression, digests | `syred` |
| Decomposition into tickets with acceptance and `blocked_by` | Orchestrator |
| Natural-language policy ("go easy on the Mac until 6") into directives | Orchestrator |
| Answering worker questions from project context; escalating the rest | Orchestrator |
| Implementation, local exploration, running tests | Worker agents |

## Dispatch packet (hub → daemon → worker)

The hub compiles a packet from the ticket (target 150–300 tokens). The worker uses its own
file tools; nobody pastes files into prompts.

```yaml
ticket: SYR-7QK3M
project: billing
repos:
  - {name: api, path: /work/.syre/tickets/SYR-7QK3M/api, branch: feat/jwt-rotation}
  - {name: web, path: /work/.syre/tickets/SYR-7QK3M/web, branch: feat/jwt-rotation}
objective: Rotate refresh tokens every 15m and retry once on 401 in the web client.
acceptance:
  - Rotate on /auth/refresh; invalidate the token family on reuse.
  - Web fetch wrapper retries once on 401.
contracts:
  - "SYR-7QK1A (done): POST /v2/auth/refresh returns {access_token, refresh_token, expires_in}"
verify: api: go test ./pkg/auth/...; web: npm --prefix web test
tools: ticket_get, ticket_check, ticket_comment, ticket_followup, ask_user
```

`contracts` come from the digests (`interface_digest`) of done tickets this one is blocked by.

## Post-run digest (daemon → hub → Orchestrator)

When a run leaves `running`, `syred`'s extractor writes a digest (target 100–250 tokens).
Full diffs, logs and transcripts stay on the machine as artifacts.

```yaml
ticket: SYR-7QK3M
attempt: 2
status: review            # review | awaiting_decision | failed
machine: bocabox (claude, opus)
duration_s: 412
git: {api: "2 files, +74 -9", web: "1 file, +28 -4"}
verify: {cmd: "api: go test ./pkg/auth/...; web: npm --prefix web test", exit: 0, passed: 41, failed: 0}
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

1. The worker finishes (one-shot exit 0, or a chat turn ends with the ticket's acceptance
   items checked or the agent saying it's done).
2. `syred` runs verification under the machine's resource envelope and one shared timeout.
   When the ticket's `verify_cmd` is empty, each bound repo runs its own `verify_cmd`, or
   the project's `verify_cmd` when the repo has none. The working directory is that repo's
   worktree (`<workdir root>/.syre/tickets/<ticket sid>/<repo>`). Every command must pass.
   A ticket-level `verify_cmd` is a single command: with exactly one binding it runs in
   that worktree; with several bindings, or with none, it runs once in the ticket workdir
   (`<workdir root>/.syre/tickets/<ticket sid>`).
   The digest records the failing repo's command and exit. Passed and failed counts are
   summed across the commands that ran. The failure tail is labelled with the repo name.
3. **Fail** and `attempt < retry_limit` (default 2): `syred` sends the compact failure tail
   back into the same agent session as the next prompt. No Orchestrator tokens.
4. **Fail**, retries exhausted: ticket → `failed` (or `awaiting_decision` when `escalate_on_blocker`),
   digest pushed.
5. **Pass**: ticket → `review`. With `autonomy.cross_review` (ticket, else project), the
   ticket stays `running` (lease held) and the hub opens a reviewer chat on the same machine:
   a different agent when one is available, else the same agent on another model, in its
   lowest-risk (read-only) mode with no ticket tools. Its prompt carries the acceptance items
   and each repo's diff against the worktree's base (fetched from the worker, about 48 KB
   at most), so it needs no tools. It answers `APPROVE` or `CHANGES: …`. Approval completes
   the run; changes go back to the author session as a follow-up turn, and after
   `retry_limit` rounds the ticket goes to `awaiting_decision`. Each verdict is a ticket comment by
   `review:<agent>`. If the reviewer can't start or fails, the run completes without review.
   Review rounds are tracked in memory, so a hub restart mid-review loses the round. Then
   delivery proceeds per [delivery.md](delivery.md).

Each loop iteration is an *attempt* row: machine, account, agent, model, timings, exit,
failure category, verify result, tokens and cost where known. Attempts feed work profiles and
placement (PRD §5.4–5.6).

## Board pulse (hub → Orchestrator)

A pulse is pushed only on actionable transitions: a batch of completions, `awaiting_decision`,
retries exhausted, followups awaiting triage, a backlog item needing decomposition, a
directive expiring, the board going idle. Routine progress is not a trigger.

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
- The pulse names tickets; details come from `backlog` or `inspect`.

## Autopilot loop

**Play** (PWA toggle or "keep going until it's done") is per project or global. It's distinct
from **Pause everything**, which is the emergency control that also suspends running work.

1. **Ready queue** (Go, every scheduler pass): dispatchable tickets in priority order, then
   age. Tickets marked `needs_decomposition` or with no repo binding are batched into one
   pulse asking the Orchestrator to decompose them via `manage_work`.
2. **Dispatch** (Go): placement (eligibility, policy, directives, headroom, locality,
   subscriptions; PRD §5.5), lease, packet, worktrees, agent launch. By default
   (`autonomy.approval_mode: autonomous`), ticket chats open in the most autonomous mode that
   still asks before commands (approval risk <= 2, e.g. `claude` `acceptEdits`, ACP engines'
   accept-edits mode), never "auto" or full access, and never above the machine's sandbox
   posture. Every command therefore reaches the worker's workdir guard, which auto-approves
   in-workdir reads, edits and non-destructive shell commands and escalates outside-workdir
   paths or destructive commands (`rm -rf` outside the workdir, `sudo`, `git push --force` to
   protected branches) to `awaiting_decision`. `codex` uses `full-auto` (`workspace-write` / `never`)
   because its OS sandbox already confines it to the workdir. Setting `autonomy.approval_mode: ask` on a project (or
   ticket) keeps interactive approval prompting.
3. **Verify and self-repair** (`syred`), as above.
4. **Blockers**: worker questions go to the Orchestrator first when the project allows it
   (existing "let the Orchestrator decide" with receipts and the override window); destructive
   or genuinely ambiguous ones stay in Decisions for the human.
5. **Scope**: followups are triaged by the Orchestrator. With `expand_scope` on, in-scope ones
   become tickets under the same epic; otherwise they're filed to backlog for the human.
6. **Done** when nothing is dispatchable, running or waiting in the project: final pulse,
   Play turns off.

## Policy directives

Natural-language requests become *directives*: typed, timed, attributed policy entries
enforced by the scheduler and the daemon.

| Directive | Effect |
|---|---|
| `machine.pause(until)` | No new work; running work finishes or is suspended (choice) |
| `machine.throttle(max_concurrency, cpu_ceiling_pct, heavy_ok, until)` | Caps; envelopes enforce CPU where the OS can |
| `machine.drain` | Finish running work, accept none |
| `provider.disable(agent or account, until, fallback)` | Skip it in placement; reroute preferring `fallback` |
| `autopilot.pause(project, until)` | Stop dispatching for the project |

- **Tighten vs loosen.** Directives that only restrict apply immediately when the Orchestrator
  sets them, attributed "user via Orchestrator", with a receipt and one-click undo. Anything that
  loosens operator policy (more slots, lifting caps or quiet hours) goes through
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
| `backlog(project?, parent?, status?, limit?)` | `list_tasks`, `get_taxonomy`; compact table |
| `manage_work(action, items[])` | create/update/cancel/requeue tickets and DAG edges, `dispatch_task` (ad-hoc), `manage_taxonomy` |
| `control(scope, target?, action, grace_s?)` | pause/resume/stop/drain/suspend at ticket, session, machine, project, fleet; `cancel_task`, `veto_task`, `suspend_session`, `resume_session`, `drain_machine`, `pause_everything`, `resume_everything` |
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
| Why it went there | `inspect kind=placement target=<task or ticket>` | `GET /api/tickets/{id}/inspect?kind=placement` | read the latest placements of a task or ticket and who decided |
| Profiles | `inspect kind=profile target=<task, ticket or work key>` | `GET /api/work-profiles?target=` or `?work_key=` | see runs, success rate, duration and peak memory per machine class |
| Attempts | `inspect kind=attempts target=<task or ticket>` | `GET /api/tasks/{id}/attempts`, `GET /api/tickets/{id}/attempts` | read each run's machine, agent, outcome, failure category, cause and `prev_attempt_id`. An ad-hoc task's lineage is followed back through the tasks it was migrated from |
| Rules | `inspect kind=rules [target=<task, ticket or work key>]` | `GET /api/placement/rules[?target=]` | read the active placement rules, all of them or only those covering a piece of work, with machine names |
| Requeue | `manage_work action=requeue items=[{id}]` | `POST /api/tickets/{id}/requeue`, `POST /api/tasks/{id}/requeue` | send a ticket back to ready, or an ad-hoc task stranded on a machine that went away back to the queue. A task that ended, or that its connected machine still runs, is refused: stop it or migrate it |
| Migrate | `manage_work action=migrate items=[{id, machine, note}]` | `POST /api/tasks/{id}/migrate` | stop a task, move its branch and uncommitted work to `machine` and start it there with a handoff note (see transfer-channel.md, "Task migration"). `id` may be a ticket (its latest task); the result is a compact summary |
| Break glass | `request_override(scope, …, duration_minutes, reason)` | `POST /api/overrides` | ask the user for a time-boxed exception: extra slots, a hold lifted, or machine policy rules suspended (`scope=policy`, `rules`) |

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
- Read before acting: `kind=attempts` shows what already happened (Syre retries tickets itself
  within `retry_limit`), `kind=profile` shows how the work behaves per class, `kind=placement`
  shows why it went where it did, and `kind=rules` shows what Syre is told to prefer.
- Failure categories: `oom`, `disk_full` and `timeout` mean a bigger machine (migrate, or let the
  retry pick a larger class); `missing_tool` a machine whose facts list the tool, else the user;
  `usage_limit` and `rate_limit` mean another account or agent; `auth`, `model` and
  `not_installed` mean the user (`ask_user`).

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
  with the orchestrator and report in `internal/eval/sched`, opens a real orchestrator chat, installs
  the skill its open carried with `chat.InstallSkills` into `chat.SkillPluginDir`, and plays
  each scenario through the chat's relayed MCP server. The scripted orchestrator takes its
  responses from that installed SKILL.md (its failure category table), so changing the skill
  changes the scores. `SYRE_SCHED_EVAL_ORCHESTRATOR=claude` plays the same scenarios with a real
  agent instead (manual, off in CI); CI uploads the scored report (`sched-eval-report`).

## Token budgets as tests

Like ka's scenario budgets, CI asserts token counts (a fixed tokenizer approximation) for:
packet ≤ 300, digest ≤ 250, pulse ≤ 120, the full Orchestrator tool schema ≤ 2,500, and
`fleet_status` summary for a 20-machine fleet ≤ 400. Regressions fail the build.

## Deferred

- Batch leases (a daemon checks out an epic or chain and runs it offline).
- Optimistic chaining on by default.
- Preemption.
