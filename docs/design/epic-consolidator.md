# Epic Consolidator (Multi-Machine Work Without Intermediate Git Pushes)

Status: built (D4 of [State between commits](factory.md#state-between-commits-d1-to-d5);
proposed 2026-12-03, SYR-SK5N6). Code: `internal/epic` (domain, `epicsql`, `epichttp`),
`internal/controller/epic_core.go` (the core's side), `internal/worker/bindings.go` (a
checkout's start), `internal/worker/pipeline/gate_run.go` (the final gate), hub-side git in
`internal/gitutil/integration.go`.

## Problem

When an epic's issues run on several machines of a Syre fleet:

1. **Pushing intermediate branches to `origin` is harmful.** Half-finished issue branches
   on GitHub/GitLab trigger CI and webhooks, pollute ref logs and fail on protected or
   read-only remotes.
2. **A live distributed filesystem is the wrong abstraction.** Agents hammer the
   filesystem; every machine works on a local native filesystem (on WSL, never
   `/mnt/<drive>`).
3. **Git sync must not cost an agent tokens.** Per `AGENTS.md`, bundling, copying and
   merging branches across machines is deterministic Go code, invisible to agents.

## The hub is the integration point

Every repo Syre works in has a **shadow repo** on the hub ([snapshots.md](snapshots.md)),
and every turn of every chat reaches it. So the hub already holds each child's work, and
its shadow repo is where an epic's work comes together. **There is no consolidator
machine**: nothing to elect, and nothing to fail over. A child's machine may sleep once its
turns reached the hub; the integration branch is always there.

An epic's **integration branch** is `syre/epic/<epic sid>` (`refs/heads/…`) in the shadow
repo of each repo its children are bound to. It starts at the commit the first merged
child started from (the default branch's), and moves only by Syre's merges.

**Hosted repos** (the hub hosts them, [githost.md](githost.md)) keep it in their shadow repo
too, not in the hosted repository: one code path, no object duplicated (a hosted repo's
shadow borrows its objects through `objects/info/alternates`), and the hosted repo's refs
stay what people pushed (a branch pushed there would run the repo's pipeline and webhooks,
the harm the consolidator avoids). The one delivery pushes to the hosted repo like any
delivery.

```
   machine A                      hub                         machine B
 ┌───────────┐  turn snapshots ┌─────────────────────┐ fan-out  ┌───────────┐
 │ child 1   │ ───────────────►│ shadow repo of app  │─────────►│ child 2   │
 │ checkout  │  (every turn)   │  refs/syre/turns/…  │ (bundle) │ checkout  │
 └───────────┘                 │  syre/epic/<sid> ◄──┤ fan-in   └───────────┘
                               │   (merges, in a     │ (on review)
                               │    temp worktree)   │
                               └──────────┬──────────┘
                                          │ final gate + one delivery
                                          ▼
                                 a machine's checkout of the branch → origin
```

## 1. Fan-out: a child starts from the integration branch

When an epic's child is dispatched to any machine (`issueChatBindings`), each repo's
binding carries `Start` (`protocol.CheckoutStart`) once the epic has an integration branch
in that repo (`epic.Service.StartFor`):

- the branch's tip, in a bundle the hub writes from the shadow repo without the branch's
  base (the default branch's commit, which the machine's repository has), put into its
  blob store once per tip;
- syred downloads it over its link (scope `epic:<epic id>`) while it makes the checkout,
  fetches it into the source repository (its checkout of the repo, else its clone under
  `.syre/clones`; a source that lacks the base fetches its remote first), makes the
  checkout at the tip on the child's branch, prepares it from `.syre/checkout.toml`
  ([checkouts.md](checkouts.md)), and drops the bundle's refs;
- `StackOn` is dropped: the integration branch already holds what the epic's children
  merged.

A child dispatched before anything was merged starts from its base branch as usual; the
fan-in merges it like any other.

## 2. Fan-in: a child that passed its gate is merged on the hub

A child's run that passes its gate moves the issue to review (`completeIssueRun`), which
publishes **`events.IssueReviewReady`** (also after a follow-up turn). The epic domain
(`OnIssueReviewReady`) queues one fan-in per repo of the child (`epic_merges`, state
`pending`) and merges what the hub has:

1. The child's work is its chats' latest stored turn of the repo (`snapshot.Latest`). A
   newer turn not on the hub yet makes it wait: the turn's `TurnSnapshotted` retries.
2. Work the run left uncommitted (a snapshot commit above HEAD) is committed on the hub
   (`gitutil.CommitSnapshotTree`: the snapshot's tree on its HEAD, as Syre, with the
   message and trailers a delivery uses), as delivery would have done in the checkout.
3. `gitutil.MergeIntoTip` merges it into the tip in the shadow repo: a fast-forward when
   the child started from the tip, else `git merge --no-ff` in a temporary detached
   worktree of the shadow repo that is always removed (like gitops' hub-side git). The
   branch moves with a guarded `update-ref`.
4. **A genuine conflict** aborts the merge and opens a **conflict-resolution issue**: a
   chore under the epic, bound to the repo, with the conflicting files listed. Its
   checkout starts on the integration branch with the conflicting work merged in and the
   conflicts left (`CheckoutStart.Merge`; `gitutil.StartMerge`); the agent resolves them
   and commits the merge. When that issue reaches review its work merges (a
   fast-forward) and the conflicting child's fan-in is `resolved`.

Fan-in states: `pending`, `merged`, `conflict`, `resolved`, `failed` (the error says why;
the child's next review tries again).

## 3. Final gate and one delivery

When every child of the epic is in review or done and every fan-in is merged or resolved,
the domain (`final`):

1. picks a linked machine (the latest merged child's, else any) and restores the
   integration branch there (`snapshot.Place`, `.syre/checkouts/<epic sid>/<repo>` on
   branch `syre/epic/<sid>`);
2. runs the gate there (`pipeline.gate`, answered by `pipeline.gated`): the epic's own
   `verify_cmd`, then each repo's gate steps (the hub-stored pipeline, else
   `.syre/pipeline.toml` at the branch's base), as an issue's gate runs;
3. on a pass, records the epic's **delivery task** (its checkouts of the branch on that
   machine) and moves the epic to review. **Approve** on that task delivers the branch
   once, as the repo's delivery mode says (a direct push of one squash/merge commit, or
   one pull request), with `MergeLanded` for the epic.

A failed gate is `gate_failed` with the failing step and output on the epic's record and a
note on the epic: fix it in a child, then `POST /api/epics/{epic}/integration/gate`.

An epic child's own **Approve** pushes nothing: its delivery record says `epic` mode
(`store.DeliveryModeEpic`, delivered: "it lands with epic …'s integration branch").
Autopilot does not call a project finished while an epic's integration still makes work
(a fan-in on its way, a conflict to resolve, the final gate due or running).

## REST

| Route | |
|---|---|
| `GET /api/epics/{epic}/integration` | `View`: `branch`, `repos` (`Branch`: repo, name, base, tip), `merges` (`Merge`: issue, repo, state, head, commit, files, resolution, error), `children` (sid, ref, title, status), `final` (`Final`: state `gating`\|`gate_failed`\|`review`, machine, task, failed step, output, error) |
| `POST /api/epics/{epic}/integration/gate` | run a failed final gate again (409 otherwise) |

Browsers get `fleet.update` kinds `epic_merge` (a `Merge`) and `epic_final` (a `Final`).

## Non-git artifacts

Files that are not git's business (a compiled binary, a screenshot, a benchmark log) move
with the transfer channel's `files` kind ([transfer-channel.md](transfer-channel.md)).

## Not done

- A child whose work is not in a chat's turns (a PTY run) is not merged: its fan-in fails
  saying the hub has no snapshot of it.
- The integration branch is not rebased when the default branch moves; delivery merges it
  as any branch.
- Removing a child from the epic after it merged does not take its work back out.

## In the web app

An epic's issue panel in Plan shows its integration
(`web/src/features/epic/EpicIntegrationPanel.tsx`, `GET /api/epics/{epic}/integration`):
the branch and each repo's tip, each child's fan-in chip (waiting, merged, conflict with a
link to the issue resolving it, resolved, failed with its error), and the final gate:
running, failed with its step and output and "Retry gate", or in review with a button to
the delivery task's review drawer. `fleet.update` kinds `epic_merge` and `epic_final`
carry their record and refresh it.