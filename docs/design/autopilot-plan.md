# Autopilot Control Plane, Permission Modes & Work Renames — Plan

Status: approved direction (ready for epic & issue breakdown).
Related: [autopilot.md](autopilot.md), [agent-chat.md](agent-chat.md), [work.md](work.md), [activity.md](activity.md), [guardrails.md](guardrails.md).

## Goals

Make **Autopilot** a first-class, calm, deterministic fleet control plane organized into two clear tracks that mirror the Work view's layout:

```
┌───────────────────────────┬─────────────────────────────┬───────────────────────────┐
│  LEFT RAIL: Queue      │  CENTER: Active Session     │  RIGHT RAIL: Decisions    │
│  (Track 1: Execution)     │  (Chat / Terminal / Diff)   │  (Track 2: Judgment)      │
│                           │                             │                           │
│  • Running work           │  • Session permission mode  │  • Waiting on you         │
│  • Queued / up next       │    (Plan / Ask / Auto /     │  • Auto-deciding (bar)    │
│  • Pre-flight steering    │     Full Access)            │  • Permissions (90s Auto) │
│  • Scheduling & routing   │  • Honest waiting state     │  • Actions (audit + undo) │
└───────────────────────────┴─────────────────────────────┴───────────────────────────┘
```

1. **Unapologetic, predictable session permission modes:** Restore `Plan`, `Ask`, `Auto` (default), and `Full Access`. `Auto` auto-approves permission prompts after a configurable countdown (**90s default**, or `Off` / `10s` / `30s` / `60s` / `90s` / `2m` / `5m`) unless denied or held; `Ask` waits forever. Safe boundaries cover the configured **workspace root** (e.g. `~/src`, `~/Projects`), not just a single checkout.
2. **Uniform, honest waiting state across all agents:** Hide per-agent MCP tool-call limits (`agy` 170s, `muse` 120s, hub default 30m) and underlying engine dormancy behind a single consistent **`awaiting_decision`** state. Sessions waiting on a decision never flip to `done`, `idle`, or `dormant`.
3. **Two-track Autopilot:**
   - **Track 1 (Execution / Left):** Deterministic scheduling granularity, model/subscription routing, exhaustion rules, verification targets, failure recovery, and conveyor-belt pre-flight steering.
   - **Track 2 (Decisions / Right):** Opt-in question autopilot (default 10m configurable grace window), tiered routing (local agent vs. Orchestrator vs. human), deterministic queue prioritization, escalation gates, and lightweight decision checkpoints.
4. **Honest Work-view naming (pre-1.0.0 clean break):** Repurpose and rename `Live work` → **`Queue`**, `Needs you` → **`Decisions`**, and `Your actions` → **`Actions`**.

---

## Guiding Principles

- **Deterministic over prompted:** Timers, routing waterfalls, exhaustion waits, failure retries, queue ranking, and checkpoint commits live in Go (`syre`/`syred`), costing zero LLM tokens.
- **No surprises by default:** Manual design/product questions never auto-decide unless the user opts into Track 2 Autopilot. Tool permissions in `Auto` mode clearly show a 90s shrinking bar so the user always knows what will happen.
- **Strict separation of concerns:** Session permission mode (`Plan/Ask/Auto/Full Access`) governs *tool execution safety*. Fleet/project Decision Autopilot governs *design, product, and workflow questions*.
- **Pre-1.0.0 clean break:** No backwards-compatibility shims, legacy route aliases, or dual-parsed config keys when renaming modes, schemas, endpoints, or UI panels.

---

## 1. Session Permission Modes & Honest Waiting State

### 1.1 The 4 Permission Modes (Session Level)

Restore four canonical modes in `internal/protocol/agentchat.go`, every chat engine (`claude`, `codex`, `grok`, `agy`, `copilot`, `muse`, `mock`), `internal/worker/drivers/approval.go`, and the web composer approval picker:

| Mode | Default? | Behavior |
|---|---|---|
| **`Plan`** | Never | Read-only planning and exploration; no file edits or mutating commands. |
| **`Ask`** | Never | Strict human gate; every permission prompt waits indefinitely (never auto-approves). |
| **`Auto`** | **Always default** | Routine actions within the configured **workspace root** run automatically (via each engine's workspace/auto mode + workspace-root guard). When a permission-needed request fires, Syre displays a **shrinking countdown line** (configurable: `Off`, `10s`, `30s`, `60s`, **`90s` default**, `2m`, `5m`) giving the user time to **Deny** or **Hold**. At 0s, Syre auto-approves with **`allow_once`** (never `allow_always`). Setting the timer to **`Off`** disables auto-approval completely (waits indefinitely). |
| **`Full Access`** | Never | Auto-approves every tool request immediately without prompting. Remains blocked on sandboxed workers per existing posture enforcement. |

**Key rules:**
- `Plan` and `Ask` are never the default for interactive chats or dispatched issues.
- **Configurable permission countdown (`Auto` mode):** Settings picker offering **`Off` (disabled — waits forever, industry default), `10s`, `30s`, `60s`, `90s` (Syre default), `2m`, `5m`**. Applies to permission prompts only (`QuestionKindPermission` / `ElicitPermission`), not design questions, and only to a managed chat's: an observed session's native permission prompt (a permission-kind question on its task) is never counted down or answered automatically, since answering it adopts the session and closes the user's CLI (agent-chat.md, "Observed sessions").
- **Auto-approval uses `allow_once`** (falling back to the first `allow*` option only if an engine has no once-scoped option) so unattended approvals never silently widen permanent permissions.
- **Real hub-side `Hold`:** Clicking **Hold** calls the hub (e.g. `POST /api/questions/{id}/hold` and `/resume`) to actually pause/resume the hub's delivery timer and broadcast held state to all connected browsers—replacing the current local-only UI freeze in `questions.store.ts`.
- **Per-machine workspace-root sandbox boundary (not single-checkout, not fleet-forced):** Update `internal/worker/chat/workdir_guard.go` (`canonicalWorkdirRoots` / `allowInWorkdir`) so each machine's `syred` resolves the safe auto-approve boundary **locally on that host** (never forcing identical directory names across Linux/macOS/Windows):
  - **Managed Autopilot runs (`<workdirRoot>/.syre/...`):** Allow the machine's `workdirRoot` (covering `<workdirRoot>/.syre/checkouts/...`, clones, and linked files).
  - **Interactive / checkout sessions:** Allow whichever local workspace root on *that* machine contains the session's `cwd` (from that machine's configured `allowed_roots` / `checkout_roots` / per-machine workspace roots first, else its locally probed `WorkspaceRoots`, e.g., `~/Projects` on macOS, `~/src` on Linux/Windows, or `D:\code` via Machine Settings). Sibling checkouts (e.g. `~/Projects/syre` creating or cleaning up `~/Projects/syre-wt-autopilot`) run smoothly without approval spam.
  - **`$HOME` / root safety guard:** Never promote `$HOME`, `/`, or a drive root (`C:\`) to a workspace root—if a repo sits directly in `~/my-repo`, fall back to that repo directory alone.
- **Hard-stop safety valves in `Auto`:** Operations reaching *outside* the machine's resolved workspace root (e.g. `$HOME`, `/etc`, system dirs), destructive operations targeting the workspace root itself (`rm -rf ~/src`), `sudo`, or `git push --force` to protected branches remain manual hard-stops even in `Auto` (no auto-approve countdown; bypassed only in `Full Access`).
- **Visual representation:** A clean, shrinking horizontal progress line on the permission item/card showing remaining time (and holding still when paused; hidden when timer is `Off`).

### 1.2 Hiding Agent Dormancy & MCP Call Limits

Today, when `ask_user` reaches `agy`'s 170s limit, `muse`'s 120s limit, or the hub's 30m default, Syre returns `"still open — STOP your turn immediately"`, the agent ends its turn, and `applyEventToSession` in `internal/controller/hub_agentchat.go` sets `cs.Status = done` (and later `idle`).

**Fix:**
1. **Decouple engine turn state from user-facing session status.** Track whether an engine turn is actively running in hub runtime state (`rt.turnActive` / `rt.turnID != ""`) rather than inferring it from `cs.Status == done | idle`.
2. **Preserve `awaiting_decision` status while any decision is open.** On `EventTurnEnd` (non-error, non-cancelled) or engine `EventStatus(idle)`, if the chat still has any open `ask_user`, `prose`, or permission decision:
   - Keep `cs.Status = awaiting_decision` and activity = `asking`.
   - Never surface `"dormant"` or `"idle"` tags on the session while waiting on a decision.
3. **Seamless wake-up on answer.** When an answer arrives (from the human, 90s permission auto-approve, or Track 2 Autopilot):
   - If an active `ask_user` or worker elicitation waiter exists, reply inline.
   - Otherwise, once the engine turn is idle, automatically deliver the answer as a `[Syre]` note in a new turn and transition the session back to `working`.
4. **Reconnect safety.** `failInterruptedChats` must skip sessions that are waiting on any open hub question (not only those with an in-memory `rt.asks` entry), so a worker reconnect never marks a parked `awaiting_decision` session as failed.
5. **Remove false urgency on manual questions.** Remove the 2-minute `BLOCKING_ESCALATION_MS` nag on manual questions (which currently fires urgent attention cues when triaging multiple parallel questions). Manual questions wait calmly and indefinitely.

---

## 2. Work View Panel & Concept Renaming

Rename the Work view's two side panels and action history across the full stack (UI labels, components, stores, CSS tokens, routes/test IDs, docs) to accurately reflect two-track Autopilot:

| Current | New (Locked) | Purpose |
|---|---|---|
| **Live work** (left rail) | **Queue** | Linear view of work in flight (**Projects** at top) plus upcoming/queued/re-queued epics & issues (**Up next** below) that can be steered before scheduler pickup. |
| **Needs you** (right rail) | **Decisions** | Unified queue of items needing judgment—whether waiting on the human, counting down under `Auto` or Track 2 Autopilot, or recently decided. |
| **Your actions** (timeline) | **Actions** | Honest, attributable history of actions taken across the fleet—tagging the actor (`You`, `Auto`, `Autopilot`, `Orchestrator`) with one-click undo/override. |
| `needs_you` (status enum) | **`awaiting_decision`** | Full-stack rename across Go `protocol`/`store`/SQLite schema, REST/WS/MCP contracts, Angular models/stores/components, CSS tokens, tests, and docs (pre-1.0.0 clean break, no compatibility aliases). |

**Notes:**
- Inside **Decisions**, clearly segment/badge items by ownership:
  - *Waiting on you* (no countdown)
  - *Auto-approving / Auto-deciding* (shrinking countdown line + Hold/Deny/Override)
  - *Recent decisions* (expandable receipts + Override / Revert)
- The **Plan** view remains the backlog/DAG authoring view; **Queue** is the operational conveyor belt showing what is running now and what is scheduled next.

---

## 3. Track 2 (Right-Side Autopilot): Decision Autopilot

Fleet-level configuration (with per-project and per-epic/issue overrides) controlling how non-permission questions are handled.

### 3.1 Decision Autonomy Modes

- **`Manual` (default):** Questions wait indefinitely for the human. Zero countdown, zero auto-answering. (Permission prompts still follow the session's `Plan/Ask/Auto/Full Access` mode.)
- **`Auto-override` (opt-in):**
  - Default grace countdown: **10 minutes (`600s`)**, adjustable in Settings.
  - Shows a calm shrinking countdown line (`Auto-deciding in 9m`) with **Hold**, **Answer now**, and **Deny / Override**.
  - When the countdown reaches 0, commits the chosen answer (via local recommendation or Orchestrator per policy) and logs it in **Actions**.
- **`Full autopilot` (opt-in):**
  - Commits immediately with zero countdown and logs the decision in **Actions** for post-hoc override. A question that is not reversible, or of a human-only category, still stops for the human (§3.5).

### 3.2 Tiered Decision Routing (Who Decides?)

Instead of sending every question to one place, users configure a **decision router** with three targets:

1. **Local agent recommendation** (0 extra LLM tokens, instant):
   - Used when the asking agent provides an explicit recommended option + rationale and the question matches allowed categories (e.g., `implementation`, `tooling`, `testing`).
   - Sends the specific recommended option label + rationale (never a blind `"Do your recommendation"` when no recommendation exists).
2. **Orchestrator review** (cross-repo / epic-aware judgment):
   - Used for cross-cutting/architectural questions, or as fallback when no local recommendation exists.
   - **Post-decision grace countdown (always after Orchestrator chooses):** Under `auto_override`, the Orchestrator reviews the question first and produces a proposed answer + rationale; the grace countdown (default 10m) starts *after* the proposal is ready. Users who do not want Orchestrator review tokens simply disable Orchestrator delegation.
   - **Dedicated Orchestrator Proposal UX in `Decisions`:** Visually distinct review layout showing:
     1. The original agent question & context
     2. The Orchestrator's **proposed answer** and **rationale** clearly separated and scannable
     3. The calm shrinking grace countdown line
     4. One-click **Hold** (pauses hub timer while you read and decide), **Accept now**, and **Veto / Choose differently** (pick another option or write a custom answer).
   - Orchestrator always has an explicit `escalate_to_human(reason)` escape hatch so it never guesses when genuinely uncertain.
3. **Human only (hard gates):**
   - A category routed `human_only` in `category_routes` (default: `product`, `risk`, `policy`; any category can be added) always halts for the human with no countdown and no timeout. This route is the one per-category hard gate.
   - Reversibility is not a route: a question that is not reversible stops under the one rule of §3.5, whatever its category.

### 3.3 Classification & Deterministic Queue Prioritization

So users working across many parallel projects always answer the highest-impact decisions first—without burning an Orchestrator turn on every incoming question:

1. Extend `ask_user` input with two lightweight, optional fields (with sensible defaults):
   - `impact`: `low | medium | high`
   - `reversibility`: `reversible | hard_to_reverse`
2. Sort the **Decisions** queue deterministically in Go and Angular:
   1. **Imminent auto-action** (active 90s permission countdown or grace window nearing expiry)
   2. **Downstream blast radius** (number of blocked issues / stalled epics from `blocks[]` & DAG)
   3. **Impact & reversibility** (`high` / `hard_to_reverse` above `low` / `reversible`)
   4. **Wait age** (oldest first)
3. Gate auto-answering on **category + reversibility + Orchestrator escape hatch** rather than fragile numeric LLM confidence scores.

### 3.4 Decision Waypoints (Roll-Forward Default + Checkpoint Rollback)

- **Default override behavior: Roll forward.** Overriding an already-committed auto-decision delivers a `[Syre]` correction note to the session, preserving good work completed since the decision.
- **Lightweight checkpoint recording:** Whenever Syre commits an auto-decision (or 90s permission auto-approval) on a git-backed session, `syred` captures the checkout's current state:
  - Record current `HEAD` SHA and, if the checkout is dirty, create a detached snapshot commit/tree ref under a private namespace **`refs/syre/decisions/<question sid>`** (never a real `git tag`, avoiding release-tag and CI pollution).
  - Store `checkpoint_ref` / `checkpoint_sha` on the `questions` row.
  - Reap private refs automatically when the checkout/issue closes.
- **Optional rollback UX:** On any auto-decided item in **Decisions / Actions**, offer:
  - **Override (roll forward)** *(default)* — send correction note.
  - **Revert to checkpoint & re-run** *(secondary escape hatch, shown when checkpoint is reachable and unmerged)* — reset the checkout to the pre-decision snapshot and resume the session with the human's answer.

---

## 4. Track 1 (Left-Side Autopilot): Queue Steering & Execution Policy

Rather than building a heavy visual CI DAG graph editor, Track 1 combines **conveyor-belt steering in the Queue rail** with **4 deterministic, composable policy blocks** (fleet defaults, overridable per project and per epic, editable in Settings UI and exportable/editable as declarative config).

### 4.1 Queue Rail: Conveyor-Belt View & Pre-Flight Steering

Expand the left rail (**Queue**) from active-only rows into two clear bands:
1. **Projects** — live active sessions/issues (grouped by project, with status and telemetry).
2. **Up next (Queued / Re-queued)** — linear ordered preview of ready epics/issues the scheduler will dispatch next, showing predicted placement (`machine · agent · model`).

**Inline pre-flight actions on queued items (before scheduler pickup):**
- **Reorder / Prioritize** (bump to top, move up/down, or pin next).
- **Hold / Veto** (pause pickup of an epic or issue without deleting it).
- **Attach pre-flight steering** (structured hints + free-text note compiled into the dispatch packet):
  - Agent / model / effort override (e.g., *"Use Fable 5.2"*, *"Run this task with muse"*)
  - Machine / OS / verification constraint (e.g., *"Build and test on Windows"*, *"Pin to daybreak"*)
  - Additional execution note passed directly into the worker's dispatch packet.

### 4.2 The 4 Deterministic Execution Policy Blocks

#### Block A — Scheduling Granularity & Affinity
- **`dispatch_unit`**: `initiative | epic (default) | issue`
  - Controls whether Autopilot prioritizes finishing one epic/initiative cleanly before spreading fleet capacity across unrelated epics, or dispatches highest-priority issues globally.
- **Epic locality / affinity**: prefer keeping sibling issues of an epic on the same machine/checkout to maximize cache & branch-stacking locality, with opt-in fan-out across machines when idle capacity exists.

#### Block B — Agent, Model & Subscription Routing
Ordered routing rules scoped by **stage/role** (`plan`, `implement`, `verify`, `review`, `orchestrate`) and optional **issue matchers** (kind, label, size/complexity, project):

- **Pool / ordered waterfall:** e.g. `[(claude-sub-1, opus, high), (codex-sub-1, gpt-5, high), (agy-1, gemini-4-neon, high)]`.
- **Selection strategy:**
  - `priority_order` — use entries in exact order until unavailable/exhausted.
  - `load_balance_even` — distribute active runs evenly across the eligible pool.
  - `best_on_machine` — pick the highest-ranked logged-in agent/model already available on the target machine.
- **On-exhaustion behavior** (integrating with existing `provider_policy.go` usage-window tracking):
  - `fallback_to_next` (default) — transparently substitute the next eligible account/model in the waterfall.
  - `wait_for_reset` — hold queued work until the preferred subscription's usage window resets instead of downgrading or switching providers.
- **Per-stage pairing:** natively supports patterns like *"Implement with Model A @ high, cross-review with Model B @ medium"* (extending `crossreview.go`).

#### Block C — Stage Pipeline & Environment Constraints
Fixed, predictable linear stages (no arbitrary graph complexity), each toggleable and configurable per project/epic:
`plan` (optional) → `implement` → `verify` (with OS/machine target constraints, e.g., Windows build/test) → `review` (cross-review agent/model) → `deliver`.

#### Block D — Failure & Recovery Policy
Extend `internal/controller/retry_policy.go` from hardcoded failure-category actions to configurable ordered recovery ladders per failure class (`verify`, `agent_error`, `timeout`, `oom`, `disk_full`, `usage_limit`, `rate_limit`, `auth`):
- Supported actions in order: `retry_same (max N)` → `switch_model_or_agent` → `migrate_machine` (or larger class) → `escalate_to_decisions` | `give_up`.

---

## 5. Epic & Issue Breakdown

Tracked under Initiative **`SYR-A5V6S-autopilot-control-plane`**, structured into 4 epics (18 issues) so each ships standalone value without blocking the next:

### Epic 1 (`SYR-MW47H-perm-modes-honest-wait`) — Permission Modes (`Plan/Ask/Auto/Full Access`), Workspace-Root Guard, Auto-Approve & Honest Waiting State
1. **`SYR-S5PQ5-approval-modes-4tier` — Protocol & Worker Modes:** Restore canonical `plan`, `ask`, `auto` (default), `full-access` in `internal/protocol`, all chat engines (`claude`, `codex`, `grok`, `agy`, `copilot`, `muse`, `mock`), `drivers/approval.go`, and the web approval picker.
2. **`SYR-QMZXW-workspace-root-guard` — Per-Machine Workspace-Root Sandbox Guard:** Update `internal/worker/chat/workdir_guard.go` so each machine's `syred` resolves the safe auto-approve boundary locally from its own configured/probed workspace roots (`~/Projects`, `~/src`, etc., plus `<workdirRoot>` for managed runs; never promoting `$HOME`/`/`/drive roots) and expose per-machine workspace root editing in Machine Settings; keep outside-workspace-root paths, root deletions, `sudo`, and protected-branch force-pushes as hard-stop manual approvals in `Auto`.
3. **`SYR-1DDSY-auto-perm-countdown` — Configurable `Auto` Permission Countdown & Hub-Side Hold:** Add Settings preset picker (`Off`, `10s`, `30s`, `60s`, `90s` default, `2m`, `5m`); start the hub timer on `QuestionKindPermission` in `auto` mode (when not `Off` and not a hard-stop), auto-approving with `allow_once` on expiry; add `POST /api/questions/{id}/hold` and `/resume` endpoints so Hold genuinely pauses/resumes the hub timer across clients; keep `Ask` infinite and `Plan` read-only. *(blocked by `SYR-S5PQ5`, `SYR-QMZXW`)*
4. **`SYR-71V7T-countdown-bar-calm-queue` — Shrinking Countdown Bar & Calm Manual Queue:** Render the shrinking countdown bar on permission/auto-override cards; remove the 2-minute `BLOCKING_ESCALATION_MS` escalation nag on manual questions. *(blocked by `SYR-1DDSY`)*
5. **`SYR-A95Z7-honest-waiting-status` — Honest Waiting Status (Hide Agent Dormancy):** Track underlying engine turn activity separately from `cs.Status`; keep sessions in `awaiting_decision` / `asking` across `agy` (170s), `muse` (120s), and 30m `ask_user` turn ends and idle closes; update `deliverAnswer` and `failInterruptedChats` for seamless wake-up and reconnect safety.

### Epic 2 (`SYR-27AYY-work-control-room-rename`) — Work Control-Room Rename (`Queue`, `Decisions`, `Actions`, `awaiting_decision`)
1. **`SYR-31XAX-rename-awaiting-decision` — Status Enum Clean Break (`needs_you` → `awaiting_decision`):** Full-stack rename across Go `protocol`, `store`, SQLite schema, REST/WS/MCP contracts, Angular models/stores/components, CSS tokens, tests, and docs (clean break, no aliases). *(blocked by `SYR-A95Z7`)*
2. **`SYR-83J35-rename-pipeline-rail` — Left Rail Rename (`Live work` → `Queue`):** Full-stack rename of labels, components, stores, layout keys, tests, and docs. *(blocked by `SYR-31XAX`)*
3. **`SYR-M15G6-rename-decisions-rail` — Right Rail Rename (`Needs you` → `Decisions`):** Full-stack rename of panel/dialog/rail labels, components, stores, and docs; clear visual badges separating *Waiting on you*, *Auto-deciding*, and *Decided*. *(blocked by `SYR-71V7T`, `SYR-31XAX`)*
4. **`SYR-R3TZ7-rename-actions-log` — Timeline Rename (`Your actions` → `Actions`):** Full-stack rename and explicit actor attribution pills (`You`, `Auto`, `Autopilot`, `Orchestrator`) on every action entry. *(blocked by `SYR-31XAX`)*

### Epic 3 (`SYR-KSCY4-track2-decisions`) — Track 2: Decision Autopilot, Orchestrator Proposal UX, Queue Ranking & Waypoints
1. **`SYR-QVX9R-question-autopilot-10m` — Opt-In Question Autopilot & 10m Default Grace:** Change default `delegation_grace_seconds` to `600s` (10m, adjustable in Settings); separate session permission auto-approve from fleet/project Question Autopilot (`manual` default, `auto_override` opt-in, `full_autopilot` opt-in). *(blocked by `SYR-1DDSY`, `SYR-31XAX`)*
2. **`SYR-EVMCR-tiered-decision-router` — Tiered Decision Router & Safety Gates:** Configurable routing rules by category + reversibility (`local_recommendation` vs. `orchestrator` vs. `human_only`), post-decision grace countdown after Orchestrator chooses, and `escalate_to_human` Orchestrator tool. *(blocked by `SYR-QVX9R`)*
3. **`SYR-PQSER-orch-proposal-review-ui` — Orchestrator Proposal Review UI in `Decisions`:** Build a clear review card showing original question + context, Orchestrator's proposed answer & rationale, shrinking grace countdown bar, and one-click **Hold**, **Accept now**, and **Veto / Choose differently**. *(blocked by `SYR-M15G6`, `SYR-EVMCR`)*
4. **`SYR-6J16V-deterministic-queue-rank` — Deterministic Queue Ranking:** Add `impact` and `reversibility` fields to `ask_user` and implement zero-token deterministic sorting (imminent countdown → downstream blocks → impact/reversibility → age). *(blocked by `SYR-M15G6`)*
5. **`SYR-7RDXB-decision-checkpoints` — Lightweight Decision Checkpoints:** Capture the checkout's `HEAD` / `refs/syre/decisions/<question sid>` on auto-decision commit in `syred`; store checkpoint metadata on `questions`; add **Revert to checkpoint & re-run** alongside default **Override (roll forward)** in the Decisions/Actions UI. *(blocked by `SYR-QVX9R`, `SYR-R3TZ7`)*

### Epic 4 (`SYR-WJSFB-track1-pipeline-policy`) — Track 1: Queue Conveyor-Belt Steering & Execution Policy
1. **`SYR-0BC4D-pipeline-up-next-steer` — "Up Next" Queue & Pre-Flight Steering:** Surface queued/re-queued epics & issues below Running in the Queue rail with predicted placement, reorder/bump, hold/veto, and inline steering notes/overrides (model, agent, OS/machine, custom note). *(blocked by `SYR-83J35`)*
2. **`SYR-RMP1P-dispatch-unit-affinity` — Scheduling Granularity & Affinity:** Implement `dispatch_unit` (`initiative | epic | issue`, default `epic`) and epic machine affinity in `scheduler.go`.
3. **`SYR-7PHCM-model-routing-policy` — Declarative Model/Subscription Routing Policy:** Implement per-stage (`plan`, `implement`, `verify`, `review`, `orchestrate`) routing waterfalls, strategies (`priority_order`, `load_balance_even`, `best_on_machine`), and exhaustion behavior (`fallback_to_next` vs. `wait_for_reset`), wired into `provider_policy.go` and `crossreview.go`. *(blocked by `SYR-RMP1P`)*
4. **`SYR-8D5WZ-failure-ladder-policy-ui` — Configurable Failure Recovery & Policy UI:** Generalize `retry_policy.go` into configurable recovery ladders (`retry_same`, `switch_model_or_agent`, `migrate_machine`, `escalate_to_decisions`, `give_up`) and build the Fleet/Project Autopilot Policy editor (Track 1 + Track 2 tabs) in Settings with declarative config import/export. *(blocked by `SYR-7PHCM`, `SYR-EVMCR`)*

### 3.5 Autopilot Answers Questions: the Ladder

**Autopilot means nothing routine waits for you.** Under either automatic level
(`auto_override` holds each automatic answer for the grace countdown, `full_autopilot`
sends it at once), a new question of a session Syre runs goes down this ladder, in Go
(`internal/question/autopilot.go`, `routeNew`), once:

1. **Routine and confident: the agent's own recommendation, zero tokens.** For an
   `ask_user` question that is its recommended option (rule `recommendation`). For a
   question read from prose (rule `prose_confident_recommendation`) it is *Go ahead* on
   a confirm and the recommended option on a choice, and the reply the agent reads is
   the hub's own sentence for that option (`proseReplyText`), as after a click.
   **Confident** (`proseConfident`) is exactly:
   - the stored reading parses and the question has a recommended option; and
   - a *confirm* that the deterministic detector shaped (source `deterministic` or
     `both`); or a *confirm* that only the classifier shaped, when its *Go ahead* quotes
     a recommendation (a sentence found word for word in the agent's message); or
   - a *choice* with exactly one option marked recommended, which is the question's
     recommendation.

   A *multi* and an *open* question are never confident. The category's route must be
   `local_recommendation` (with `answer_source = orchestrator` every question goes to
   rung 2).
2. **Routine, but not confident or without a recommendation: the orchestrator decides**
   (rule `orchestrator`; an open question, a choice without a stated preference, a
   multi). With no orchestrator running the question stays open for the human. *You
   decide* is never sent by anyone but the user: the orchestrator's decision naming it
   is refused.
3. **Not reversible: it stops for the human.** One rule for every source
   (`notReversible`): an `ask_user` question its agent marked `hard_to_reverse`, or a
   prose question of `elevated` stakes (a prose reading that cannot be parsed counts as
   elevated). The card says so. The setting **`not_reversible_timeout`** (`unlimited`,
   the default, or `1h`, `30m`, `15m`, `10m`, `5m`, `1m`; no other value is accepted)
   says how long it waits: with a timeout, the question goes down the ladder as a
   routine one when `created_at + timeout` passes (rule `not_reversible_timeout`; under
   `auto_override` its answer is still held for the grace countdown). The deadline is
   stored on the question and re-armed from it when the hub starts, the card counts down
   to it with **Hold**, and a change of the setting moves it. This setting replaced
   `auto_answer_hard_to_reverse` and the safety-valve category list: a category that
   must always stop is routed `human_only` (§3.2).
4. **Never:** a question of an observed session Syre has not adopted (once adopted, its
   open question and every later one are a managed session's; an *Adopt and reply* is
   the user's answer), a permission prompt (those follow the session's permission mode),
   a hard stop, a `human_only` category, and anything under the `manual` level. None of
   these gets a timeout.

A prose question the classifier may still reshape is not decided until the classifier
finished (bounded by its timeout) or was skipped; then the ladder runs once, on the final
reading. If the hub restarts while a classification is out, that question stays open for
the human.

**Loop cap.** After `autopilot_loop_cap` automatic answers in a row in one session
(default 5, 1 to 50), by the recommendation or the orchestrator, with no message and no
answer of the human's in between, the next question stops for the human and says why
("Autopilot answered 5 in a row: checking in"). A human message, answer, override or
dismissal starts the count again. The count is read from the stored questions (an
automatic answer the human wrote after is marked on its row), so it survives a restart.

**Audit.** Every automatic answer is recorded like any other (cause actor `system`,
source `autopilot`; the orchestrator's under its own actor) and names the rule that
fired, on the question (`delegation.rule`), in the timeline event, in the Decisions log
and on the answered card. It keeps its checkpoint, so *Override* and *Revert to
checkpoint & re-run* (§3.4) apply. A question autopilot left with the human records
`left_with_user` with the reason (`not_reversible` or `loop_cap`).

---

## 6. Locked Design Decisions

1. **Panel & log names:** **`Work Pipeline`** (left rail), **`Decisions`** (right rail), **`Actions`** (action history).
2. **Status enum:** Rename `needs_you` → **`awaiting_decision`** across the entire stack (pre-1.0.0 clean break; existing local DBs/state wiped rather than migrated).
3. **`Auto` permission timer:** Configurable via Settings range picker: **`Off` (disabled, waits forever), `10s`, `30s`, `60s`, `90s` (default), `2m`, `5m`**.
4. **Per-machine workspace-root sandbox boundary:** Relax safe auto-approve boundaries from the single checkout to **each machine's locally resolved workspace/projects root** (`allowed_roots` / `checkout_roots` / locally probed `WorkspaceRoots` such as `~/src` on Linux/Windows or `~/Projects` on macOS, plus `<workdirRoot>` for managed runs — never forcing one directory name across the fleet, and never promoting `$HOME`/`/`/drive roots). Expose per-machine overrides in Machine Settings. Keep outside-workspace-root paths, root deletions, `sudo`, and protected-branch force-pushes as manual hard-stops in `Auto` (bypassed only in `Full Access`).
5. **Orchestrator proposal review flow:** Countdown runs **after** the Orchestrator chooses, backed by a dedicated **Decisions** review UX showing the original question, Orchestrator's proposed answer + rationale, shrinking grace bar, **Hold**, **Accept now**, and **Veto / Choose differently**. Users who want zero Orchestrator review tokens disable Orchestrator delegation.
