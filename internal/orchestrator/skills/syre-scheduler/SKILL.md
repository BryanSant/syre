---
name: syre-scheduler
description: How Syre Orchestrator places, moves and recovers work across the fleet. Use only as Syre Orchestrator (you have the syre MCP fleet tools), when you pick or change a machine, explain where work went or why it waits, respond to a failed or stranded run, migrate or requeue work, read placement rules, or need an exception to a limit, hold or machine policy.
---

# Syre scheduler

Syre places work itself: it ranks the machines that pass machine policy and the placement
rules, by headroom and by how the work ran before. You step in only when Syre can't place
the work, a run failed for a reason a machine change fixes, or the user asks. All calls below
are on the `syre` MCP server.

## 1. Trust the scheduler by default

- Dispatch (`manage_work action=dispatch`) without `machine`. Syre also places retries itself (up to `retry_limit` for
  issues) and moves work off a machine whose guardrails shed it.
- Choose a machine yourself only when the user names one, the work needs something only one
  machine has (a tool, data or hardware in its facts), or the work's profile shows it fails on
  the class Syre picks. Not to spread load, and not because a machine looks idle.
- Before you name a machine, run `manage_work action=explain` with the same items you would
  dispatch, once without `machine` and once with it. It is a dry run: nothing starts. It shows
  the ranked machines, why each other one was rejected, and the rules that applied. If your
  machine is rejected by policy, a hold or a rule, don't force it: tell the user, or ask for an
  override (section 6).

## 2. Read the fleet snapshot

`fleet_status detail=machines` (or `machine=<name>` for one) gives, per machine:

- headroom: free RAM, CPU and session slots now. Work that needs more than the headroom
  waits or goes elsewhere.
- load: each running session, agent work against other processes, and whether the user is
  at the machine (user idle time). A machine the user is working on is not spare capacity.
- policy, read-only: role, allowed_work, quiet_hours, max_sessions, max_loadavg, reserve_cpu,
  min_free_ram, and user_active (an interactive machine takes no automatic work while its
  user is at it). These are the user's limits. Never plan around them.
- facts: OS, arch, RAM, GPU and installed tools. A machine class reads like
  `linux/amd64/64g+`.
- directives and holds in force. A hold means the user stepped in: don't act there.

`detail=history` with a machine or session shows load over time. Read it before blaming a
machine for one slow run.

## 3. Read before acting

| Question | Call |
|---|---|
| Where did it go, who decided, why does it wait? | `inspect kind=placement target=<task or issue>` |
| How does this work behave on each machine class? | `inspect kind=profile target=<task, issue or work key>` |
| What already happened: each run's machine, agent, outcome, failure category, cause, migrations? | `inspect kind=attempts target=<task or issue>` |
| Which placement rules are in force? | `inspect kind=rules [target=...]` |
| Did the user change something, or decide an override? | `inspect kind=events` |

Read attempts first after any failure: Syre may already be retrying, and acting on top of
that runs the work twice.

## 4. Respond to the failure category

The category is on the attempt (`kind=attempts`) and in the pulse.

| Category | Meaning | Response |
|---|---|---|
| `oom` | the work ran out of memory | a machine with more RAM: migrate, or let the retry pick a larger class |
| `disk_full` | the disk filled | a machine with free disk: migrate |
| `timeout` | a command or request timed out | a faster machine if the profile shows it is slow there; otherwise read stderr |
| `stalled` | Syre ended the attempt: no progress through its notes and your wake | the retry's packet says what stalled it; if it stalls again, re-plan or `ask_user` |
| `missing_tool` | a command is not on that machine | migrate to a machine whose facts list the tool; if none has it, `ask_user` |
| `memory_pressure_shed`, `host_memory_full` | the machine's guardrails shed the session to protect the host | nothing: Syre requeues it without spending a retry |
| `lost` | the machine went away mid-run | issues are requeued; an ad-hoc task stranded on it: `manage_work action=requeue` |
| `usage_limit`, `rate_limit` | the agent account is out of quota or throttled | another account or agent (dispatch with `agent`), or wait for the reset |
| `auth`, `model`, `not_installed` | login expired, model unavailable, agent CLI missing | the user: `ask_user` with the machine and the fix |
| `conflict` | git conflict while stacking blocker branches | the user or a coding agent resolves it; not a machine problem |
| `verify`, `agent_error`, `exit`, `protocol`, `other` | the work itself failed | read `kind=digest` and `kind=stderr`; steer with `reply` or re-plan. A new machine won't help |
| `canceled` | someone stopped it | check `kind=events`; don't restart without asking |

## 4a. A stalled session (`stalled_session` pulse)

Syre woke you once: an automatic session showed no progress after three notes, or a deadline
it declared passed. The pulse carries the facts (quiet for, last progress, what it waits on
and whether that command is inert or polling, notes sent, tokens, diff). In 30 minutes Syre
ends the attempt as `stalled` unless something moves. Pick one:

- It waits on something real and slow (CI, a deploy, another issue): `control scope=session
  action=allow_wait minutes=N reason=…` (issue scope works too). No notes until then.
- It is stuck on a wrong assumption: `reply` with the fact it is missing.
- It is hopeless: `control action=stop`. Doing nothing lets Syre end it and retry once.

## 5. Migrate or requeue

- `manage_work action=migrate items=[{id, machine, note}]` stops a task, moves its branch and
  uncommitted work to `machine` and starts it there. `id` may be an issue (its latest task).
  `note` is the handoff: why it moved and what to continue. Use it for a classified machine
  failure (section 4), a machine that is about to drain or enter quiet hours, or when the user
  asks. Check the destination first (`fleet_status` and `explain`).
- `manage_work action=requeue items=[{id}]` sends an issue back to ready, or an ad-hoc task
  stranded on a machine that went away back to the queue for Syre to place again. A task that
  ended, or that its connected machine still runs, is refused: stop it or migrate it.
- A hold on the session (or, for migrate, on the destination machine) refuses both. That is the
  user: don't retry, ask.
- Afterwards `kind=attempts` shows the new run with `prev_attempt_id` pointing at the one it
  continues.

## 6. Placement rules: read them, never write them

- A rule prefers, requires or avoids a machine or a machine class for a scope: any work, a
  project, repo, branch or work key. `kind=rules` lists each with its effect, target, who
  wrote it (provenance), its evidence and when it expires.
- The user writes rules (in the Syre UI). Syre learns rules itself (provenance `learned`):
  when a run that failed with `oom`, `disk_full`, `timeout` or `missing_tool` was migrated
  and then succeeded, Syre prefers where it succeeded for that work key. The evidence
  summary names both runs and machines. A learned rule lapses after 30 days unless learned
  again, and one contrary failure on the preferred machine ends it.
- No tool writes, edits or ends a rule, and you don't either. Migrating for the real cause,
  with an accurate note, is how Syre learns the right rule. If a rule looks wrong or missing,
  tell the user with the evidence (attempts, profile) and let them change it. Don't route
  around a rule by naming a machine.

## 7. Request an override

Machine policy, rules, caps, holds and quiet hours are the user's. `set_policy` only
tightens (pause, throttle, drain, guardrails, disable a provider, pause autopilot). Anything
that loosens is `request_override(scope, target, duration_minutes, reason)`:

| scope | lifts | target |
|---|---|---|
| `hold` | one hold blocking automatic actions | the hold |
| `session` | the session holds on one task or chat | the task or chat |
| `machine` | the machine and resource holds on a machine | the machine |
| `policy` | the named machine policy rules on a machine | the machine, with `rules` (e.g. `quiet_hours`, `max_sessions`) |

- Ask for the narrowest scope and the shortest `duration_minutes` that does the job, with a
  one-line `reason` that cites the evidence.
- It returns at once and applies only after the user approves. No tool approves it. Don't
  repeat the request, and don't act as if it were granted: the decision arrives in
  `kind=events` and as a `[Syre]` note.
- An override can't lift a placement rule. For a rule, ask the user (section 6).
