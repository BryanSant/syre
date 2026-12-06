# New session: a project-first work context (design)

Status: agreed 2026-11-28 (SYR-H2N68). Nothing here is built yet.

## Problem

The New session dialog (`web/src/app/layout/session-dispatch-modal.component.ts`) asks for
a machine, a folder and an optional "New worktree branch". Opened from the Orchestrator's
Terminal button, nothing says which project, issue or repo that branch is for, so the
field is a guess. People think in projects and work items, not in folders and branches.

## Entry points and what each already knows

| Entry point | Where | Knows | Asks |
|---|---|---|---|
| Pipeline: Agent chat / Terminal | Work, left rail | nothing | everything, defaults from recent use |
| Orchestrator tab `+` menu | Work, tabs | nothing | as above |
| Orchestrator chat header: Terminal | Work, chat header | the chat's machines (scope) and folder | project (optional) |
| Palette: New agent chat… / New terminal… | everywhere (⌘K) | the current view: a selected project or issue on Plan, a machine on Fleet | what the view doesn't say |
| Plan: New task | Plan, header | the board's project filter (if one) | work item, repo |
| Issue panel: Work on it (new) | Plan, issue panel | project, issue, its repo bindings | where (machine), agent |
| Projects and repos: Chat on a repo | Projects dialog | project, repo | work item (optional) |
| Machine detail: Terminal / New chat | Fleet, machine detail | the machine | project (optional) |
| Phone: inbox | Mobile | nothing (phone sessions are rare) | as Pipeline, one screen at a time |

Observe shows sessions only and has no New session entry.

## The flow

One shared **work context** with five steps. A step is skipped when the entry point (or
the steps before it) already answers it, and every answer can be changed on the summary
line at the top.

1. **Project**: from the entry point; else the project of the selected issue, the board's
   filter or the most recent session; else asked. "No project" is always an option and is
   what a plain shell uses.
2. **Work item**: an existing initiative, epic or issue of the project (search by ref or
   title), or **New task** typed as one line (created as an issue in the project when the
   session starts). Skipped with no project.
3. **Repo(s)**: the work item's repo bindings, else the project's repos. Pick one or
   several, or type a path, a forge URL or `ssh://host/dir`. Skipped with no project.
4. **Branch / worktree**: shown only once a repo is known. Default derived from the work
   item: `<type>/<issue-ref>` (e.g. `feat/syr-h2n68-work-context`); for a new task, a
   slug of its line. "Work in the checkout (no worktree)" is a toggle.
5. **Where and what**: machine (the scorer's suggestion first: checkout locality, headroom,
   machine policy), then Agent (account, model) or Terminal (shell).

**Plain shell stays one click.** Terminal from Pipeline, the palette or a machine opens a
shell in the home folder at once, with no project. The dialog only opens when the user
holds ⌥ (or picks "Terminal in a project…" from the menu next to the button).

## Mockups

Desktop, opened from an issue (project, issue and repo known):

```
┌ New session ─────────────────────────────────────────────────────────┐
│ Syre › SYR-H2N68 Project-first New session flow › syre       [edit]  │
│                                                                      │
│ Branch   [ feat/syr-h2n68-work-context          ]  ☐ no worktree     │
│ Where    [ bocabox ▾ ]  checkout here · 18 GB free                   │
│                                                                      │
│ (•) Agent   [ Claude 2 ▾ ]  [ Opus · high ▾ ]                         │
│ ( ) Terminal                                                         │
│                                                                      │
│ Prompt  [ Implement the work context component…                  ]   │
│                                             [ Cancel ]  [ Start ▸ ]  │
└──────────────────────────────────────────────────────────────────────┘
```

Desktop, opened from Pipeline with ⌥ (nothing known):

```
┌ New session ─────────────────────────────────────────────────────────┐
│ Project   [ Syre ▾ ]           (recent: Syre, jk, Left City, none)    │
│ Work      [ Search SYR-… or type a new task                    ]     │
│           ↳ New task: "Fix the flaky proctree test"                  │
│ Repo      ( ) syre  ( ) syre-web  [ path, URL or ssh://… ]           │
│ Branch    (appears once a repo is chosen)                            │
│ Where     [ bocamacmini ▾ ]                                          │
│ (•) Agent  ( ) Terminal                                              │
│                                             [ Cancel ]  [ Start ▸ ]  │
└──────────────────────────────────────────────────────────────────────┘
```

Phone, one step per screen, a summary line that grows:

```
┌──────────────────────┐   ┌──────────────────────┐   ┌──────────────────────┐
│ New session          │   │ Syre                 │   │ Syre › SYR-H2N68     │
│ Project              │   │ Work item            │   │ Branch               │
│ ▸ Syre               │   │ [ search / new task ]│   │ [ feat/syr-h2n68-…  ]│
│ ▸ jk                 │   │ ▸ SYR-H2N68 Project… │   │ Where [ bocabox ▾ ]  │
│ ▸ No project (shell) │   │ ▸ New task…          │   │ [ Agent ] [ Terminal]│
│                      │   │                      │   │ [      Start ▸      ]│
└──────────────────────┘   └──────────────────────┘   └──────────────────────┘
```

## Data and component

- `WorkContext { projectId?, issueId?, newTaskTitle?, repoIds[], paths[], branch?, worktree: boolean, workerId?, kind: 'chat' | 'terminal' }`.
- `SessionDispatchRequest` grows `context?: Partial<WorkContext>`, which each entry point
  fills with what it knows; `ViewUiStore.newSession(kind, context)`.
- `<sy-work-context>` replaces the branch field and the folder part of the context bar in
  the session dialog. Steps skip themselves from the context they receive.
- Starting: a new task is created first (issue in the project, with the repo bindings),
  then the session is dispatched with `issue_id`, `repo_id`, `branch` and
  `use_worktree`, so the work key, placement locality (SYR-WCH0N) and Run on (SYR-0M4QQ)
  all apply. Built (SYR-177GB) as one request: `POST /api/tasks` with
  `new_task: {title, kind?, repo_ids?}`. The hub creates the issue (kind from the
  branch's type prefix, else feature) in the backlog, binds the repos, dispatches, and
  moves it to running. If the dispatch fails, the issue stays in the backlog, the error
  names it, and the dialog retries on it.
- Ending (SYR-80X5C): a direct session on an existing lease-less issue in backlog,
  ready, review, awaiting_decision or failed also moves it to running, and the task remembers
  where it came from (`tasks.issue_from`). When the last direct session on it ends and
  the issue is still lease-less and running or awaiting_decision, it goes to review if those
  sessions left changes (commits, diff or dirty files), else to awaiting_decision if the session
  failed (never failed: an interactive exit code is no verdict), else back where it came
  from (backlog for a new task). An issue comment says which session ended and how.
  Autopilot (leased) issues are untouched.
- An agent chat started on an issue (`POST /api/chats` with `issue_id` or `new_task`) is
  one direct session for the life of the chat, as a terminal session is until it exits.
  The hub backs it with a chat task (origin `direct`, mode `chat`) and moves the issue to
  running when the chat is created; the issue stays running across every turn. The task
  is `running` while a turn runs and `idle` between turns (the chat is open and waits for
  the user). No turn ends the session, however it ends: a stopped turn, or one that fails
  with an error, leaves the chat open and usable, so its task goes idle.
- The session ends once, and its end moves the issue on as above: when the user stops
  the chat or deletes it (`completed` between turns, `canceled` when that interrupts a
  turn), cancels its task (or Stop everything does: `canceled`), or removes its machine
  from the fleet (`failed`: the chat can no longer take a turn there, as a terminal
  session its machine lost fails). That machine-removed end is the only failed chat
  session, so only it sends the issue to awaiting_decision. Changes are judged over the
  whole session: a turn whose digest names no changes keeps the ones an earlier turn
  reported, so review follows when any turn left changes. Chats are never archived, and
  retention only compacts their events, so nothing else ends one. A turn the user sends
  to a chat whose session ended starts a new session: a new task, and the issue runs again
  from where the last session left it.
- **End session** ends the session, not the chat. The web app shows it while a chat holds
  an open session on an issue (the chat is an agent chat with `issue_id` and `task_id`,
  and that task is the chat's own direct chat session, `mode` chat and `origin` direct
  with `parent_chat_id` the chat, not yet ended), so never on plain chats, autopilot's
  issue chats or Orchestrator chats: in the chat's header (the Work tab's session strip
  and the chat view), and in the issue panel's Sessions list next to each open session.
  It calls `POST /api/chats/{id}/stop` with `grace_s` 10 (Stop everything's grace; without
  a grace the same route only stops the turn, which is the chat's Stop). Between turns it
  acts at once and the task ends `completed`; during a turn it first asks "Stop the
  current turn and end the session?", the turn is stopped within the grace and the task
  ends `canceled`. The hub's message shows beside the control when it refuses. However a
  chat's session ends, the hub writes a notice line into its transcript: "Session ended:
  issue moved to Review." (the status the issue moved to), "Session ended: the issue
  stays Running while another session is on it." or "Session ended." (an issue autopilot
  holds, or one the user already moved). The composer stays usable; the next message
  starts a new session, the issue runs again and End session comes back.
- A hub restart or a machine that drops off and comes back does not end the session: a
  chat task is no PTY session the machine lists, so neither the lost-task reconcile nor
  the orphan policies touch it, and a turn the machine lost fails in the chat
  (`failInterruptedChats`), leaving the session idle and the issue running.
- The session holds no capacity of its own: its task never takes a machine slot
  (the slot count leaves out the task behind a user's chat), a project slot (project caps skip it) or a
  subscription run slot (a chat leases its subscription without one). Its turns count
  where every chat's turn counts, through the chat's status (routing counts, the web's
  slot counts).
- Between turns the Plan board shows the issue in Running with "Waiting for you", as it
  does for a terminal session at its prompt (`waiting_input`, or a shell with no command
  running): the card says so when every open direct session on the issue waits for the
  user.
- For a rule about idle sessions (not built), the task records when the session's last
  turn ended (`tasks.turn_ended_at`, `turn_ended_at` in the task JSON) and when its agent
  last reported anything (`tasks.agent_active_at`, `agent_active_at`; written at most every
  15 s while the agent streams, and at every turn end). Both reach the web app with the
  task (`/api/tasks`, the fleet snapshot and `task` updates).

## Review decisions (2026-11-28)

1. "New task" creates the issue when the session starts.
2. Branches are named `<type>/<issue-ref>` (feat/bug/chore from the issue kind) for now.
   Many teams already have a convention, so a configurable template with substitutions
   comes later (its own issue).
3. ⌥-click plus a menu entry opens the dialog; a plain click stays the one-click shell.

## Follow-up issues

1. SYR-K4JBS-work-context-ui: `<sy-work-context>` with the five steps and skip rules (desktop).
2. SYR-AMPHF-work-context-entry: entry points pass their context (the table above),
   including a Work on it button in the issue panel; ⌥-click and the menu entry.
3. SYR-177GB-work-context-task: New task creates an issue with repo bindings before dispatch.
4. SYR-F74TA-work-context-phone: phone layout, one step per screen.
5. SYR-G6YRY-work-context-e2e: e2e for each entry point's prefill and the one-click shell.
6. SYR-3XZER-branch-template: configurable branch-name template (later).
