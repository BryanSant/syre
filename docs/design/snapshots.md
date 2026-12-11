# Turn snapshots and the hub's shadow store (design)

Status: built (D1; captures, general restores and the token-budgeted replay D4). Linked from [factory.md](factory.md#state-between-commits-d1-to-d5); a
domain as [modules.md](modules.md) describes.

Git records commits; agents work between them. Syre now records the state of every
checkout a chat works in at the start and end of each turn, keeps that history on the
hub, and serves diffs, forks and reverts from the hub's copy, so they work while the
machine is asleep and from a phone. It is the base the review drawer (D2), machine switch
and the epic consolidator (D4) and agent blame (D5) build on.

## A snapshot

A snapshot is the working tree of a checkout recorded as a commit under a private ref,
without touching the working tree, the real index or HEAD
(`gitutil.CreateCheckoutSnapshot`, one helper for every `SnapshotKind`: `decision`,
`turn_before`, `turn_after`, `capture`):

- a **clean** tree's snapshot is HEAD itself;
- a **dirty** one is staged into a temporary index (`git read-tree HEAD`, `git add -A`),
  written as a tree and committed on top of HEAD with Syre's identity and a
  `syre-snapshot:<kind>` message: tracked changes, deletions and untracked files that are
  not ignored;
- a tree **unchanged** since the previous snapshot reuses its commit (no new object);
- snapshots are never tags.

Turn refs are `refs/syre/turns/<chat sid>/<seq>/<repo>/before` and `/after`, where
`<repo>` is the repo's name made safe for a ref (`gitutil.RefSegmentFor`). Decision
checkpoints keep `refs/syre/decisions/<question sid>` and are the same helper.

### Bounds

| Bound | Default | Past it |
|---|---|---|
| Per file | 8 MiB (`gitutil.DefaultSnapshotMaxFileBytes`) | the file is left out (HEAD's version stays in the snapshot's tree) and recorded as skipped (`file_too_large`) |
| Per turn, across its repos | 64 MiB of changed files (`DefaultSnapshotMaxTurnBytes`) | the remaining files are skipped (`turn_too_large`) |
| Time per repo | 5 s (`DefaultSnapshotBudget`) | that repo records **no snapshot** for the turn (state `none`, with the reason); the turn is never blocked |

Skipped files are in the turn's record (`skipped`: path, size, reason) and shown with it.

## What is snapshotted

| Checkout | Snapshotted |
|---|---|
| A chat's checkouts Syre made ([checkouts.md](checkouts.md)): an issue chat's per-repo checkouts (multi-repo), an ad-hoc task's checkout of a project repo | always |
| A forked chat's restored checkouts, a switched chat's (with no managed checkouts) | always (`snapshot_chats.checkouts_json`) |
| A direct chat in a person's own checkout of a known repo | only when the repo opted in: `PUT /api/snapshots/repos/{repo}/settings {"direct": true}` (off by default) |
| An observed session (an agent CLI started outside Syre) | not yet: the same opt-in is meant to cover it, but syred does not snapshot observed sessions in D1 |
| Side conversations (a question's hidden chat) | never |

The hub decides when it builds a chat's open: `AgentChatOpen.Snapshots` carries the
chat's sid and its repos (a managed checkout is named by its binding's repo, whose id is
now `TaskRepoBinding.RepoID`; any other by its folder). Each prompt carries its turn's
number, `AgentChatPrompt.TurnSeq`, which the snapshot domain hands out per chat
(`snapshot_chats.next_seq`). A turn without one (a steer that started a turn) takes none.

## On the machine

syred's chat manager (`internal/worker/chat/snapshots.go`) takes the **before**
snapshots when a prompt is sent, after the checkouts are provisioned and before the
engine sees it, and the **after** snapshots when the turn ends, fails, is cancelled or is
cut by a closed engine, before the issue gate runs. Repos go one at a time within the
turn's total cap. The turn's record (`protocol.TurnSnapshot`: per repo its checkout,
checkout, base, refs, commits, HEADs, skipped files, errors) goes to the hub as
**`snapshot.turn`**, spooled (`final_status`), so it survives hub sleep and syred
restarts.

The refs live in the checkout's own repository (a checkout Syre made is a local clone,
not a worktree: they never reach the repository it was cloned from), and only until the
hub has the turn: `snapshot.stored` drops them.

## The hub's shadow store

Every repo Syre works in, hosted or not, has a bare **shadow repo** on the hub at
`<git dir>/shadow/<repo id>.git`, made by the git host's bare-repo machinery
(`githost.Service.Shadow`: no reflog, no automatic gc; a hosted repo's shadow borrows the
hosted repo's objects through `objects/info/alternates`, so pushed commits never travel
again). A shadow repo is not a hosted repo and no URL serves it.

```
syred                                      hub
  snapshot.turn {chat, seq, repos...}  →   rows recorded (pending)
                                       ←   snapshot.pull {pull id, checkout, refs, have}
  bundle refs ^have; blob.put (scope: pull id) over the link
  snapshot.pushed {pull id, bundle digest | none | gone}  →
                                           fetch the bundle into the shadow repo, point the
                                           turn's refs, diff before..after, row stored +
                                           TurnSnapshotted (one transaction)
                                       ←   snapshot.stored {chat, seq, repo, checkout}
  drop the turn's local refs
```

- **What the hub has** (`have`) is every commit of the row (base, HEADs, before, after)
  and the 30 newest turn tips the shadow repo already holds, filtered to the objects it
  has. The bundle is incremental against them: after the first turn of a repo it is a few
  kilobytes. The first bundle of an external repo carries its history up to the turn (a
  hosted repo's history is already there).
- **Everything travels on the link** (the blob store and the existing upload and download
  paths, F2 and F5b), so machines the hub attaches to over SSH or the local socket work
  as joined ones do.
- **Idempotent and catching up**: rows are unique per (chat, seq, repo), so a replayed
  record changes nothing; a pending row is pulled again whenever its machine is current
  on a new link (`fleet.Watcher.Current`), and a pull answered after a newer one replaced
  it is ignored. A turn whose objects are gone from the machine is `failed`.
- **Rows** (`internal/snapshot/snapshotsql/schema.sql`, its own schema file): chat, turn,
  seq, repo, machine, source, checkout, base, before/after commits and HEADs, state
  (`pending`, `stored`, `failed`, `none`), stats, the changed files with blob SHAs
  (`git diff --raw` and `--numstat`, renames detected) and the skipped files.
- **Event**: `snapshot.TurnSnapshotted` (chat, issue, turn, seq, repo, machine, commits,
  stats), appended in the transaction that stores the row. The review domain outdates
  the inline comments whose lines the turn changed ([review.md](review.md)). Browsers get
  a `fleet.update` of kind `turn_snapshot` with the row.
- **Commits that are no turn's** (a delivered merge, for the provenance domain:
  [provenance.md](provenance.md); the default branch's new head, for an epic's
  integration branch: [epic-consolidator.md](epic-consolidator.md)) come the same way: `FetchCommits` sends `snapshot.pull`
  with `commits` (and the target `branch`) to the machine of the work's latest turn, which
  names them `refs/syre/fetch/<pull id>/<commit>` in its checkout (fetching the branch from
  its remote first when one is missing), bundles them without what the hub has and drops
  those refs; the hub fetches the bundle, points the refs the caller asked for (the
  provenance domain's `refs/syre/provenance/<commit>`, the epic domain's
  `refs/syre/epic/<sid>/default`) and drops the fetch refs. A shadow
  repo that has the commits only gets the refs.

## REST

Every route reads the hub's shadow repo, so the diffs work with the machine offline.
`{chat}` is a chat's id or sid; every route is a person's.

| Route | |
|---|---|
| `GET /api/chats/{chat}/snapshots` | `ChatView`: the chat's turns (seq, turn id, totals) with each repo's row, `latest_seq` (the last turn numbered: its rows are missing or pending until the hub has it), and `fork` (`from_chat_id`, `from_seq`, `native`) for a forked chat |
| `GET /api/chats/{chat}/snapshots/diff` | `?repo=&scope=&from_seq=&to_seq=&from=&to=`: `DiffView` (from, to, files, stats) |
| `GET /api/chats/{chat}/snapshots/file` | the same plus `path`, `old_path`: `FileView`, each side's text capped at 1 MiB, `binary` (a NUL byte, or not UTF-8) without text |
| `POST /api/chats/{chat}/snapshots/fork` | `{seq, machine}` (machine: id, sid or name; empty: the chat's): 201 `ForkResult` |
| `POST /api/chats/{chat}/snapshots/revert` | `{seq}`: `RevertResult` |
| `GET`/`PUT /api/snapshots/repos/{repo}/settings` | `{direct}` |

**Scopes** (`snapshot.DiffScope`): `merge_base` (the checkout's base .. the latest turn's
end), `last_commit` (HEAD at the latest turn's end .. that end: the uncommitted work),
`last_turn` (the default), `turn_range` (turn `from_seq`'s start .. turn `to_seq`'s end,
the latest when omitted: "diff from here" and one turn's diff), `commits` (any two full
object names the shadow repo has). A chat that works in several repos names one.

## Captures

A machine's checkouts **now**, outside any turn, brought into the shadow repos so another
machine can carry the work on (a migration, a machine switch): `Service.Capture` sends
`snapshot.capture` with each repo's checkout and what the shadow repo has; the machine
snapshots it (`SnapshotCapture`, `refs/syre/capture/<op>/<repo>`, larger bounds than a
turn's: 256 MiB a file, 1 GiB in all, 2 minutes; a file past them stays behind and is
named), bundles it without what the hub has, puts the bundle into the hub's blob store
over its link (scoped to the op), drops its ref and answers `snapshot.captured` (commit,
HEAD, branch, skipped files). The hub fetches each bundle into the shadow repo and keeps
the capture's ref until the caller `Release`s it.

**When the machine is offline**, the state the hub has is what moves: `Service.Latest`
is each repo's newest stored turn of the chats (after, else before), and says when a newer
turn was recorded but never pulled. `Service.Changes` lists what changed between two
commits of a shadow repo (the files a handoff note names).

## Restores

`Service.Place` restores snapshots as checkouts on any linked machine, whichever machine
took them (`snapshot.restore`, mode `checkout`): per repo a target commit, a commit the
machine probably has (the bundle leaves out what it reaches; a machine that lacks it is
sent a full bundle), and a branch; one folder `<dir>` for all of them. The hub names the
target `refs/syre/place/<op>/<repo>` only while it writes the bundle; the machine drops
that ref once the checkout holds it. The machine first fetches every repo's bundle into its
repository of the repo (its checkout, else a clone of the remote, else an empty
repository), then makes each checkout ([checkouts.md](checkouts.md)), reusing one Syre
made there before; a failure removes the checkouts it made, so **every repo is restored,
or none**. `Unplace` (mode `remove`) removes checkouts a later step no longer wants. A
fork, a migration, a machine switch and an epic's final gate all restore this way.

## Fork from turn N

A new chat whose checkouts are the chat's at the end of turn N, on a chosen machine:

1. Turn N's snapshots are restored (`Place`) on the machine at
   `<workdir root>/.syre/checkouts/<fork sid>/<repo>` on branch `syre/fork/<fork sid>`:
   HEAD is the turn's HEAD and the turn's uncommitted work is uncommitted again.
2. **Context**: when N is the chat's latest turn, the new chat runs on the same machine
   and its agent account can fork (claude `--fork-session`, codex `thread/fork`, ACP
   `session/fork`), the new chat forks the agent's own session (`ForkOf`, `ForkFrom`).
   Otherwise its first prompt carries a **raw-tail replay** of the chat's transcript up to
   turn N (below). It is shown in the transcript as a Syre note.
3. The new chat is idle and direct (no issue), on the machine, in the restored checkout
   (several repos: their parent folder), and its own turns are snapshotted.

## Raw-tail replay

A chat's conversation for an agent that has none of it (a fork that cannot fork the
agent's session; a chat switched to a machine its session file could not follow it to,
[agent-chat.md](agent-chat.md#switching-machines); an agent session, of any engine, that
could not be resumed and was replaced by a new one, [agent-chat.md](agent-chat.md)): `Service.History` groups the chat's
events into turns (the user's prompt, the agent's messages, Syre's notes, each tool call's
title and files, verbatim), keeps **whole turns, newest first, within the token budget**
(`tokenbudget.Estimate`; `[snapshots] replay_tokens` in hub.toml, default 40,000; a newest
turn alone over it keeps its last entries), and renders them oldest first inside
`<syre-session-history chat=…>` with a pointer line for the turns left out ("Older turns
1..K of N are left out to stay within B tokens; chat X has them"). No model summarizes it.
A fork's and a switch's replay waits in `snapshot_preambles` and the chat's next prompt
takes it once (`TakePreamble`).

The third trigger is not stored: the hub cannot know of a session lost on the machine
before the prompt it would go with is on its way. syred's engine (ACP, claude, codex)
asks for it while it sends the new session's first prompt (`agent.chat.history.request`, answered by
`Hub.onAgentChatHistoryRequest` with `Service.HistoryBefore`): the same turns, budget and
block, without the turn being sent, whose prompt and notes the prompt has already. When
that turn's prompt already carries a history (its note starts a `<syre-session-history>`
block: a stored preamble went with it), the answer is empty, so a prompt never carries
two.

## Revert files to turn N

On the chat's own machine, which must be linked, while no turn runs: `snapshot.restore`
(mode `revert`) brings turn N's objects (bundle as above) and runs
`gitutil.RevertToSnapshot` in the chat's current checkout of each repo: HEAD back to the
turn's HEAD, the working tree to its tree, the index to HEAD, later untracked files
removed. The files the snapshot skipped (named in its commit's message, so a snapshot
whose only changes were skipped is a commit too) are left as they are: the snapshot has
no copy of them. The merged-branch guard (`checkCheckpointNotMerged`) refuses a branch whose
commits are already merged into the default branch. The next turn's before snapshot
records the reverted state.

## Retention

| What | When it goes |
|---|---|
| Captures' refs in a shadow repo | when the migration or switch that made them ends (`Release`) |
| Rows and shadow refs of a chat | when the chat is deleted (`events.ChatDeleted`), or its project (`ProjectDeleted`) |
| Rows and the shadow repo of a repo | when the repo is deleted (`RepoDeleted`) |
| An issue's chats' rows and shadow refs | **90 days after the issue's work landed** (`MergeLanded`: `snapshot_chats.delivered_at`; `snapshot.Config.DeliveredFor`), by the `snapshots` retention step |
| A chat without an issue | kept until it is deleted |
| The machine's refs | as soon as the hub stored the turn; a deleted chat's are reaped there too (`snapshot.reap`, when the machine is linked) |
| Objects of reaped turns in a shadow repo | `git gc --prune=1.hour.ago` after the retention step reaped refs there (a delivered commit the provenance domain pinned, `refs/syre/provenance/*`, keeps its history) |
| Bundles in the blob store | the collector's usual day of grace; pending pulls' and restores' bundles are pinned (`blob.Referrer`) |

Rows are in the domain's own tables, so the 30-day compaction of `chat_events` never
touches them ([retention.md](retention.md)); they back D2's review and D5's provenance.
Removing a checkout (after delivery, or a failed run's retention) removes its refs with
it (`gitutil.RemoveCheckout` reaps `refs/syre/*`): the hub pulls each turn as it ends, so
only a turn whose pull has not happened by then is lost.

## MCP

`inspect kind=snapshot target=<chat>` (one enum value: the Orchestrator's schemas are
2,054 of 2,500 tokens with it) reads the hub's rows: one line per turn and repo, `#2 api
stored 2 files +5 -1`, with a row's error and up to three skipped files, a fork's origin
first; `repo=` narrows it. Two turns are about 30 tokens. Not added: `manage_work
action=fork` (a fork is a person's choice of machine and turn; if the Orchestrator should
request one it would only request it). An agent reads an issue's change from the hub
with the Issue/Worker profile's `issue_get view=diff|file` (D2, [review.md](review.md)).

## Not done (D1)

- Observed sessions are not snapshotted (see the table above).
- A fork's or revert's partial failure leaves what it made on the machine (a checkout, a
  branch); the error names the repo.
- A revert is not itself a turn: undoing it means reverting to a later turn.

## In the web app

- **Per-turn badges** (`web/src/features/snapshot/TurnChanges.tsx`): every finished turn
  of a chat's transcript shows its change (`+42 −8 · 3 files`), or "snapshot pending",
  "no snapshot" or "snapshot failed" with the reason, and a mark for files left out as too
  large. The rows load once per chat (`ChangesStore`) and follow `fleet.update` kind
  `turn_snapshot`, which carries the row (`FleetUpdatePayload.turn_snapshot`). Turns map
  to the transcript by `turn_id`.
- **Turn actions**: View turn diff (`turn_range` from = to = seq), Diff from here
  (`turn_range` from = seq), Fork from here (a machine picker; the new chat opens, and its
  transcript says what it was forked from, from `fork`), Revert files (a confirm listing
  the turn's files; disabled while a turn runs or the machine is offline).
- **The changes drawer** (`web/src/features/changes/`): the file rail beside the selected
  file in the virtualized code view (`web/src/shared/code-view/CodeView.tsx`: only the
  rows in view are in the DOM, syntax colors tokenized lazily per visible chunk with a size
  cap, intra-line marks, unified and side by side, side by side collapsing to unified below
  760 px, long lines scrolling sideways). Scopes: whole change (`merge_base`),
  uncommitted (`last_commit`), last turn, turns N to M. Binary and capped sides show a
  placeholder; on a phone the drawer is the whole screen and the rail a list.
