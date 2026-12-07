# Review: rounds, seen files, inline comments and Change Guides (design)

Status: built (D2), backend; the review drawer is to be built in the Solid app. Linked from
[factory.md](factory.md#state-between-commits-d1-to-d5); a domain as
[modules.md](modules.md) describes, on top of the snapshot domain
([snapshots.md](snapshots.md)). Delivery modes are [delivery.md](delivery.md);
cross-review's place in an issue run is [autopilot.md](autopilot.md#verification-gate-and-self-repair).

Review was a text card: an agent's summary, Approve, and a Request changes note that
started a new terminal session. It is now a review of the change itself, read from the
hub's shadow repo (so it works while the machine sleeps and from a phone): the diff in any
scope with what each person has already seen, comments on lines that become one Request
changes, a reviewer agent's guided walk through the change, and every verdict kept as a
round.

## What a review is about

A review's **subject** is an issue's work (across its runs and their chat), or a task's
when the task has no issue (a chat's or a terminal session's work). Every route names a
task (`{task}`: id or sid); a task of an issue opens the issue's review. The change is the
**author chat**'s turn snapshots: the issue's chat that does its work (not a question's
side conversation, not a reviewer), the task's own chat for a task. A terminal session's
task has no snapshots: its review has rounds and verdicts but no diff.

## Rounds

Every verdict is a **round**, numbered from 1 per subject, a person's and a
cross-reviewer's alike (`review_rounds`):

| Field | |
|---|---|
| `reviewer` | `person` or `agent` (a cross-reviewer) |
| `verdict` | `pending` (an agent reviewer at work), `approved`, `changes_requested`, `failed` (the reviewer could not give one; the run went on without review) |
| `heads` | per repo, the latest stored turn's snapshot (`commit`) and its HEAD (`head`) when the round was decided: what it reviewed |
| `note` | a person's summary, a reviewer's requested changes |
| `comments` | the inline comments the round's Request changes carried |
| `guide_id` | a cross-reviewer's Change Guide |

"What changed since the last verdict" is the latest round that reviewed the work
(`approved` or `changes_requested`) to now: its heads are the start. A decided round
publishes `review.RoundDecided` (outbox, in the round's transaction).

### A person's verdict

`POST /api/tasks/{task}/review {decision, note}`, a person's route (an MCP credential gets
403: the Orchestrator's credential is no way around Review):

- **Approve** runs the repo's delivery mode ([delivery.md](delivery.md)).
- **Request changes** needs a note or at least one open inline comment. The open
  comments and the note are compiled into **one** message (below), which reaches the
  agent as **the next turn of the work's chat** when it has one: an issue's turn takes the
  issue from review back to running (`SendIssueTurn`); a dormant chat is opened again on
  its machine, in its own worktree. Only a terminal session's task falls back to the old
  paths: typed into the session while it runs, else a follow-up terminal session in the
  same checkout. The comments it carried become `sent` with the round's number; when the
  message did not reach the agent (its machine is offline), they stay open.

The delivery record (`store.Review`: decision, delivery mode and status, PR, Expedite) and
the decision timing (`review_decisions`) stay the legacy core's; the domain calls it
through `review.Delivery`.

### Cross-review

With `autonomy.cross_review` on (issue, else project), an issue run whose gate passed
opens an agent round before the issue reaches review:

1. The domain waits (45 s at most) until the run's latest turn is in the shadow repo
   (`snapshot.ChatView.Settled`: every numbered turn recorded, none pending).
2. It records a `pending` round (with the run's digest and summary, so the run can be
   ended after a hub restart) and a `pending` guide, then asks the core for a reviewer chat
   (`review.Reviewers`): on the author's machine and folder, a different agent (or the
   same agent on another model; the routing policy's review stage first), its lowest-risk
   approval mode, origin `review`.
3. The reviewer's prompt carries the acceptance items, the last verdict and its note
   (round 2 and later), and per repo the range (the whole change, or what changed since
   the last verdict), every changed file with its line counts (the `--stat`), and a diff
   capped at 6 KiB per file and 24 KiB in all. It reads the rest itself, read-only: the
   Issue/Worker MCP tool **`issue_get view=diff`** (`path=`, `repo=`, `since=base` for
   the whole change; 48 KiB per read) and **`view=file`** (a file at the change's end,
   numbered lines) serve the hub's copy, and its working folder holds the change too.
4. It answers `APPROVE` or `CHANGES: …`, then a Change Guide in a fenced json block. Its
   turn's end (or error) goes to `review.Service.ReviewerDone`: the guide is stored, the
   verdict is the round's, an issue comment by `review:<agent>` records it, and the run
   **completes** (approved, or the reviewer failed), the changes go to the author's chat as
   its next turn, or, after `retry_limit` agent rounds in a row asking for changes, the
   issue goes to `awaiting_decision`.

**A hub restart loses nothing.** At start (`Reconcile`) every pending round and guide is
read against its reviewer chat: one that answered is processed as its turn's end, one
whose turn failed, whose chat is gone or that never started fails (the run completes
without review), one still working is left to its turn's end. Only the first finish of a
round acts (`pending` to a verdict is one conditional update), so the event and the
reconcile never both act.

Why `issue_get` and not the Orchestrator: reviewers are issue chats, whose MCP tools are
the Issue/Worker profile (no schema budget is spent there), and the Orchestrator's
schemas stay at 2,054 of 2,500 tokens. A new tool was not needed: `view` is a parameter
of the read-only tool the reviewer already has.

## Diff scopes and seen files

`GET /api/tasks/{task}/review/diff?scope=&repo=&from_seq=&to_seq=` is the snapshot domain's
diff for every repo of the change (or `repo`), each file overlaid with the person's seen
state and its comments' counts:

| Scope | Range |
|---|---|
| `merge_base` (default) | the checkout's base .. the latest turn's end |
| `last_commit` | HEAD at the latest turn's end .. that end (the uncommitted work) |
| `last_turn` | the latest turn's start .. its end |
| `turn_range` | turn `from_seq`'s start .. turn `to_seq`'s end (the latest when 0): "since turn N" |
| `since_verdict` | the last verdict's heads .. the latest turn's end (`merge_base` before any verdict) |

**Seen** is per person, file and blob (`review_seen`): marking a file seen records its
blob and the range's end. It stays seen while the file's blob is that blob; a turn that
changes the file makes it unseen again, and `seen_commit` says where the person last saw
it: `GET …/review/file?…&since_seen=true` diffs the file from there ("diff since I last saw
it"). `POST …/review/seen/all` marks every file of a diff seen. Other people's seen files
are theirs.

## Inline comments

A comment (`review_comments`, sid `rc…`) is anchored to a repo, a file, a side and lines
of a commit the shadow repo has:

| Side | `commit` is | Lines |
|---|---|---|
| `new` | the diff's end | `line_start`..`line_end` of that file |
| `old` | the diff's start | the same, of the start's file (removed lines) |
| `file` | the diff's end | none: the whole file |

`to` is the diff's end when it was written. Status: `open` (the next Request changes
carries it), `sent` (`sent_round`), `resolved` (a person), `outdated` (Syre). A person
edits an open comment's body, resolves a comment or opens it again; Syre sends and
outdates.

**Request changes is deterministic.** `review.Compile` orders the comments by repo, file,
lines, side, time and id, groups them under one heading per file, quotes each comment's
lines (8 at most, 160 characters each, numbered, in a fence longer than any backtick run
they hold) from the hub's shadow repo, and quotes the comment's text. The same comments
give the same message whatever order they come in:

````
Review round 2 requested changes with 2 inline comments.

Close, two things.

## internal/count.go

Lines 3-5:
```
3 | func Count() int {
4 | 	return 1
5 | }
```
> Return the count, not a constant.

## README.md

The whole file:
> Document the flag.

Address every point, then end your turn.
````

A Request changes without inline comments is the person's note as they wrote it.

**Outdated is deterministic.** On `snapshot.TurnSnapshotted` (subscriber
`review.outdate-comments`), each sent comment of the turn's subject and repo is checked
against the turn's end: a `new`-side comment is outdated when a hunk of
`git diff -U0 <commit> <end> -- <path>` touches its lines (an insertion touches the lines
on either side); a `file`-side comment when the file changed at all; an `old`-side
comment when the file changed since the diff it was written on (`to`). A comment only
goes from sent to outdated, so a repeated event changes nothing.

## Change Guides

A guide (`review_guides`) is an agent's ordered walk through the change: a summary and
sections, each with a title, a rationale and refs (`repo`, `path`, `start`, `end`: lines
of the change's end, 0 the whole file). It is parsed from the last fenced json block of
the reviewer's answer that holds sections (`review.ParseGuide`: 40 sections, 20 refs
each, bad paths and repos outside the change dropped, a single repo filled in); without
one the guide is the answer's plain text (`structured: false`).

`ranges` are what it explains (per repo `from`..`to`); `since_verdict` says they start at
the last verdict's heads: round 2's guide explains what changed since round 1's verdict.
A cross-reviewer writes one with each verdict; a person asks for one any time with
`POST /api/tasks/{task}/review/guide` (cross-review on or not; a guide being written is
returned as it is). It runs as a reviewer chat on the author's machine (which must be
linked); its prompt is the cross-reviewer's without a verdict.

## CI on the review

`GET /api/tasks/{task}/review/ci`: per repo of the change, its head (HEAD at the latest
turn), Syre's pipeline run at that commit on the branch when one ran (the pipeline
domain), and the forge's checks of it for an external remote (F8a's `CommitChecks`, 10 s
at most), each summarized as `none`, `pending`, `passed` or `failed`.

## REST

Every route is a person's (`reviewhttp`).

| Route | |
|---|---|
| `GET /api/tasks/{task}/review` | `View`: subject, rounds, next round, pending cross-review, last verdict, latest guide, heads, comment counts |
| `POST /api/tasks/{task}/review` | `{decision: approved\|changes_requested, note}`: `DecisionView` (round, comments sent, how the changes went, the delivery record, the prompt) |
| `GET /api/tasks/{task}/review/diff` | `?scope=&repo=&from_seq=&to_seq=`: `DiffView` |
| `GET /api/tasks/{task}/review/file` | the same plus `path`, `old_path`, `since_seen`: `FileResult` (the snapshot domain's `FileView`, the person's seen row, the file's comments) |
| `PUT /api/tasks/{task}/review/seen` | `{repo, path, blob, commit, seen}` |
| `POST /api/tasks/{task}/review/seen/all` | `{scope, repo, from_seq, to_seq}`: `{marked}` |
| `GET`/`POST /api/tasks/{task}/review/comments` | `?status=`; `{repo, path, side, line_start, line_end, commit, to, body}` (201) |
| `PATCH`/`DELETE /api/review-comments/{comment}` | `{body}` (open only) or `{status: open\|resolved}`; 204 |
| `POST /api/tasks/{task}/review/guide` | 202 `Guide` (pending) |
| `GET /api/tasks/{task}/review/ci` | `CIView` |

Errors: 404 not found, 400 invalid, 409 no snapshots of the change (or no run to decide
on), 503 no reviewer can run now. Browsers get `fleet.update` of kinds `review_round`,
`review_comment` and `review_guide`. Veto stays `POST /api/tasks/{id}/veto`.

## What moved, what stayed

| Moved into `internal/review` | Stayed in the controller |
|---|---|
| Cross-review state (`h.cross`, in memory) → `review_rounds` and `review_guides` rows; the reviewer prompt, the verdict and guide parsing, retry counting, reconcile at start | Whether cross-review applies, who reviews (routing policy, `pickReviewer`, read-only mode) and the reviewer chats themselves (`coreReviewers`); what a verdict does to the issue run (`coreReviewRuns`: complete, escalate, next turn, issue comment) |
| The verdict route `POST /api/tasks/{task}/review` (now a domain person route) and every review route | The delivery record (`store.Review`), delivery modes, PR tracking and PR review comments, Expedite, decision timing, acceptance (`/api/tasks/{id}/acceptance`), Veto |
| Rounds, seen files, inline comments, guides, the diff overlay, CI on the review | Request changes' delivery (`deliverChanges`, through `review.Delivery`), now as the next turn of the work's chat |

Moving the delivery record would move delivery with it (PR polling, merge, stacked
retargeting all write it); it stays the core's until delivery is a domain.

## Retention

Rows go with their project (`work.project_deleted`); comments and seen files with their
repo (`work.repo_deleted`). They are the domain's own tables, so the 30-day event
compaction never touches them. Storage line "Review rounds, comments and guides". When
the work lands, the provenance domain keeps the comments that left the review (sent,
outdated, resolved: `Service.Delivered`) with its record of the merge, so Agent Blame
shows them on the lines they were about after the review is gone
([provenance.md](provenance.md#what-is-recorded-when-work-lands)).

## In the web app

The review drawer (`web/src/features/review/ReviewChanges.tsx`, in the changes drawer of
[snapshots.md](snapshots.md#in-the-web-app)) opens from Plan's review panel ("Review
changes"), from a Work session tab ("Review", a chat with a task), and on a phone from the
session view, where it is a full-screen sheet with the files as a list.

- **Toolbar**: scope (whole change, uncommitted, last turn, since turn N, since the last
  verdict once there is one), repo (several repos), side by side, Blame, Guide.
- **File rail**: status, path (a rename as old → new), line counts, the seen checkbox,
  "changed since you saw it", open, sent and outdated comment counts; seen progress and
  "Mark all seen". Alt+] and Alt+[ step to the next and previous unseen file, Alt+Y marks
  the file seen and steps on.
- **Inline comments**: the code view's line action (+ on a line, `c` or Enter, Shift to
  pick several lines) opens a composer under the lines; "Comment on file" writes a whole
  file comment. A comment written on this diff's commit of its side hangs under its lines;
  one written on another version (sent, outdated) is listed above the file with its
  round. Open comments can be edited; any can be resolved, reopened or deleted.
- **Change Guide panel**: the summary and the sections; a ref opens its file at its line
  (expanding a fold); "since the last verdict"; pending, failed, "Generate guide".
- **Verdict bar** (sticky): CI chips per repo (Syre's pipeline run, the forge's checks),
  the pending cross-review banner, the rounds, Approve with the delivery preview, Request
  changes (N) with an optional summary, Veto.
- **Live**: `fleet.update` kinds `review_round`, `review_comment` and `review_guide`
  carry their record; a stored turn of the author chat reloads the diff.

## Not done (D2)
- A guide needs the author's machine linked to run its writer; the diff, comments and
  seen files do not.
- A comment is not re-anchored when lines above it move; it keeps its commit and lines
  (the UI shows it at its commit).
- An `old`-side comment is outdated by any change to its file, not only to its lines.
- Pending cross-review rounds whose reviewer stays "working" with its machine gone stay
  pending until the machine reports the turn's end.
