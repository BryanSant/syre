# Provenance: Agent Blame (design)

Status: built (D5), backend; the gutter blame is to be built in the Solid app. Linked from
[factory.md](factory.md#state-between-commits-d1-to-d5); a domain as
[modules.md](modules.md) describes, on top of the snapshot domain
([snapshots.md](snapshots.md)).

`git blame` says which commit last changed a line. When an agent wrote the commit, that
is not the question a person or the next agent has: they want the issue the line was
written for, the chat and the turn that wrote it, what the prompt asked, what was decided
on the issue, what the reviewer said about it, and what its resolution said. Agent Blame answers that from the hub, for
any line of a repo Syre delivered work into, and keeps answering after a squash or a
rebase outside Syre and after the 30-day event compaction.

## What is recorded when work lands

Delivery publishes `events.MergeLanded` (a direct merge, a PR Syre merged, one the PR
poll saw merged). The subscriber `provenance.record-merge` records, at once and in the
event's handler, the **merge**: its repo, commit and branch, the issue (id, sid, title),
the task, the chats that did the work (an issue's author chats, oldest first; a task's own
chat), the last chat's agent and model, the issue's resolution (else the task's summary), its
**pinned decisions** (decision comments not superseded) and its **review comments** of the
repo (below) as they are at that moment. Then, in the background, it computes the
merge's **hunks**:

1. **The delivered range, on the hub.** The merged commit must be in the repo's shadow
   repo. A hosted repo's shadow repo borrows its objects, so it is. Otherwise the domain
   asks the snapshot domain to fetch it (`snapshot.Service.FetchCommits`): the same pull
   path turn snapshots travel (`snapshot.pull` with `commits`, a bundle through the blob
   store, `snapshot.pushed`), from the checkout the work's latest turn ran in. syred names
   the commits `refs/syre/fetch/<pull id>/<commit>` for the bundle and drops those refs
   after; a commit its checkout lacks (a merge a forge made) is fetched from the
   checkout's remote first. In the shadow repo the commit is pinned as
   `refs/syre/provenance/<commit>`, so it and its history outlive the turns' refs. The
   range starts where the commit left the target branch: a merge commit's first parent;
   else the commit's parent, walking back over the commits that are the work's own
   commits rebased (their stable patch ids are the branch's): a squash is one commit, a
   rebase or a fast-forward the branch's commits.
2. **Attribution through the turns.** The work's turn snapshots of the repo (every chat
   of the work, in the order the turns ran) are chained into commits of their trees:
   the work's base, then each turn's start (a change between turns is no turn's) and end
   (the turn's), then the delivered commit (what the merge changed on its own: a conflict
   resolution). `git blame` of the chain's tip, limited to the lines the range added,
   names for each line the chain commit that last changed it, hence the turn. git's own
   line tracking does the work; no fuzzy matching is involved here. The chain's commits
   are referenced by nothing: the shadow repo's gc drops them.
3. **Hunks.** Each run of added lines one turn wrote is a hunk (`seq` 0: no turn's): its
   file and lines in the merged commit, the chat, turn and its id, the agent and model,
   the first 240 characters of the turn's prompt, and the **fingerprints**: per line the
   first 8 bytes of the SHA-256 of its normalized text (trimmed, inner whitespace runs as
   one space; a line with no letter or digit is trivial and has none), the same for up to
   three lines before and after the hunk, and the hunk's hash (SHA-256 of its normalized
   lines).

**Review comments.** The work's inline review comments ([review.md](review.md#inline-comments))
that reached the agent or a person settled are part of the record: `sent` (a Request
changes carried them, `round` says which), `outdated` (sent, then a turn changed their
lines: most often what they asked for) and `resolved`; `open` ones never left the review.
The domain asks the review domain through its own interface (`provenance.Reviews`,
satisfied in the composition root over `review.Service.Delivered`) and keeps, per comment
of the merge's repo, its id and sid, file, side, the lines and commit it was written on,
its author, the first 400 characters of its text, its round and status
(`provenance_comments`, written in the merge's transaction). A comment was written on a
turn's snapshot; when the hunks are computed its lines are mapped into the merge's end
(`git diff -U0 <its commit> <to> -- <file>`: lines after a change move with it, lines a
later turn rewrote map onto what the turn put there, a file gone leaves it unplaced).

| Merge state | |
|---|---|
| `pending` | landed; hunks not computed yet |
| `recorded` | hunks stored; `source` is `commit` (the merged commit's lines), `snapshots` (the commit could not be had: base .. the last turn's end, the snapshot's lines) or `none` (neither: the merge's facts only) |
| `failed` | could not be computed (`error`); the merge's facts stay |

A merge waits up to 5 minutes for its work's last turns to reach the shadow repo
(`snapshot.ChatView.Settled`), then computes with what is there. When the machine that
holds the commit is not linked, the merge stays pending; it is computed when that machine
is current on a link again (`fleet.Watcher.Current`) and at the hub's start (`Reconcile`).
After a day (`Config.FetchFor`) the domain's retention step records it from what the hub
has. Everything is idempotent: a merge is unique by its event and by its repo's commit.

## Trailers

Syre's direct merges and the auto-commits delivery makes (what a run left uncommitted in
Syre's checkout, committed before the merge or push: [checkouts.md](checkouts.md)) carry two
git trailers naming the work:

```
Write notes

Syre-Issue: I7QK3M
Syre-Chat: C9X2PA
```

`Syre-Issue` is the issue's sid (none for a task without an issue), `Syre-Chat` the sid of
the chat that did the work. They are on by default; a repo opts out with
`PUT /api/provenance/repos/{repo}/settings {"trailers": false}`. A commit that is a
rebased or amended copy of Syre's keeps them, and blame finds the work by them.

## Lookup

`BlameLine(repo, path, line, commit?, text?, before/after?)` reads the line at a commit the
shadow repo has (none given: the asking chat's latest stored turn of the repo, else the
repo's newest recorded merge) and says how it knows, always:

| Confidence | How |
|---|---|
| `exact` | `git blame -L` on the shadow repo names a commit that is a recorded merge; the hunk covering the line there (by the blamed line's number in that commit) is the turn |
| `trailer` | the commit git blame names is not recorded, but its `Syre-Issue` / `Syre-Chat` trailers name recorded merges of the repo; their hunks of the file are matched by fingerprint |
| `fingerprint` | nothing else: the line and up to three lines on each side are fingerprinted and matched against the repo's recorded hunks of that file, newest merge first. The first hunk that holds the line with at least half of the window's non-trivial lines agreeing at the same offsets wins (a trivial line, a brace or a blank, needs two agreeing lines). The answer carries `match: {context, of}`: how many of the window's lines agreed. **Probable, not certain**, and shown as such |
| `none` | no recorded merge explains the line (`note` says why) |

A commit the hub lacks (a squash or rebase pushed outside Syre, which the hub never
fetched) cannot be blamed or read; the asker passes the line's text (and the lines around
it) and gets a fingerprint match, with a note that the hub lacks the commit.

Every answer with a merge also carries that merge's **review comments** on the line
(`comments`, five at most, most closely tied first, each with its `anchor`): `line`, the
comment's lines hold the blamed line (an exact answer of the merged commit itself, whose
line numbers are the merge's); `hunk`, they overlap the hunk the line is in (all a
fingerprint or trailer match knows); `file`, a comment on the line's file as a whole.

`BlameFile(repo, path, commit)` attributes every line of a file in one request: one
`git blame` of the file, each blamed commit looked up once (a merge, else its trailers),
the other lines matched by fingerprint (a trivial line with no match takes its neighbours'
attribution when both agree). Lines with the same attribution are contiguous **ranges**;
the merges they name come once, in `merges`.

## REST

Every route is a person's (`provenancehttp`); `{repo}` is a repo's id or sid.

| Route | |
|---|---|
| `GET /api/provenance/repos/{repo}/blame` | `?path=&line=&commit=&chat=&text=&before=&after=` (`before`, `after` repeat, three at most): `LineBlame` |
| `GET /api/provenance/repos/{repo}/blame-file` | `?path=&commit=`: `FileBlame` |
| `GET /api/provenance/merges/{merge}` | `?path=`: `{merge, hunks}` |
| `GET`/`PUT /api/provenance/repos/{repo}/settings` | `{trailers}` |

Errors: 404 not found (a repo, a commit the hub lacks for `blame-file`, a file the commit
lacks), 400 invalid (a path, a line past the end, a binary file), 409 the hub keeps no
shadow repos.

## MCP

- **Issue/Worker profile: `code_blame`** (`path`, `line`, optional `repo`, `commit`,
  `text`). On every issue chat (and on the universal issue bus, scoped to its projects),
  so a worker asks why a line exists before changing it. Without a commit it reads the
  chat's own latest turn snapshot, so the lines its checkout has are blamed through the
  history the shadow repo holds. The answer is a few lines, under 200 tokens (780
  bytes; over it whole lines go, least telling first: a second review comment or
  decision, the summary, the prompt):

  ```
  api internal/auth/rotate.go:42 exact
  issue I7QK3M "Rotate refresh tokens", chat C9X2PA turn 2, claude opus
  prompt: Rotate refresh tokens every 15 minutes and revoke the family on reuse
  summary: Refresh tokens rotate on /v2/auth/refresh; reuse revokes the family.
  decision: Keep the 15-minute window; mobile clients refresh on resume.
  review r1 outdated by alice on this line: Revoke the whole family, not just this token.
  landed 1a2b3c4d5e6f in main on 2026-12-06
  ```

- **Orchestrator: `inspect kind=blame repo=<repo> path=<file>:<line>`**, the same text,
  read at the repo's newest recorded merge. One enum value and a few words of the tool's
  description: the Orchestrator's schemas are 2,064 of 2,500 tokens with it.

## Retention

The domain's tables (`provenance_merges`, `provenance_hunks`, `provenance_comments`,
`provenance_repo_settings`, its own schema file) are never compacted: they go with their repo (`work.repo_deleted`)
or project (`work.project_deleted`), and nothing else deletes them. They outlive what they
were computed from: the turn snapshots are reaped 90 days after the work landed, the
chats' detailed events after 30 days, a review's comments go with its project, but a
merge keeps its prompt snippets, summary, decisions and review comments, and the chat's
transcript (user and assistant text, which compaction keeps)
is still there to open. The pinned commits (`refs/syre/provenance/*`) keep the delivered
history in the shadow repo. The domain's retention step (`provenance`) deletes nothing: it
settles merges pending for over a day. Storage line "Provenance (agent blame)".

## In the web app

The changes drawer's **Blame** toggle (`web/src/features/provenance/BlameGutter.tsx`)
asks `blame-file` once per opened file at the view's end commit (cached per repo, path and
commit) and draws a gutter column in the virtualized code view: one block per range in the
color of its merge, labelled on its first line (or the first line in view) `I7QK3M · claude
· turn 4`. Exact ranges are solid, trailer ranges solid with a mark and "via trailers",
fingerprint ranges dashed and faded with "probable" (never shown as certain); lines no
recorded work explains have no block. A label opens the line's detail (`blame?line=`):
the confidence in words, a fingerprint's `context` of `of` lines, the issue title, the
turn's prompt, the summary, the pinned decisions, the review comments on the line (author,
"on this line" / "on lines 4–6" / "on the file", round and status, their text), and
links to the chat at the turn
(`/<chat sid>?turn=<turn id>`: the short link keeps its query, and the transcript pages
older history in until the turn is there and brings it into view) and to the issue.

## Not done (D5)
- A merge whose commit could not be had is recorded from the snapshots; it is not fetched
  again later (the trailers still find it).
- Lines are attributed to the turn that last wrote them, not to earlier turns that wrote
  an identical line elsewhere; a hunk does not follow its lines through later merges
  except by blame (exact) or fingerprints.
- A review comment is tied to a blamed line by its lines in the merged commit; once later
  merges move those lines, only a lookup through that merge (exact, trailer, or a
  fingerprint of its hunk) finds it.
- A repo's default branch head is not the default commit for a hosted repo's lookups; the
  newest recorded merge is.
