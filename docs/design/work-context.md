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
  the same direct session: the hub backs it with a chat task (origin `direct`, mode
  `chat`) and moves the issue to running when the chat is created. The task ends when the
  chat's turn ends (completed, canceled for a stopped turn, failed on an error), when the
  chat is stopped or deleted, or when the task is canceled, and its end moves the issue on
  as above (changes come from the turn's digest). The chat's next turn starts the session
  again. A hub restart does not end it: a chat task is no PTY session the machine lists.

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
