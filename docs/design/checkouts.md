# Checkouts: one layout, local clones, checkout prep

Status: built (D3 of [State between commits](factory.md#state-between-commits-d1-to-d5)).
Code: `internal/gitutil` (`layout.go`, `checkout.go`, delivery in `delivery.go`),
`internal/worker/checkout` (`.syre/checkout.toml`), `internal/worker/bindings.go`
(provisioning, and a checkout's start from an epic's integration branch),
`internal/worker/snapshot` (a checkout restored from the hub's shadow repo: a fork's, a
migration's, a machine switch's, an epic's final gate's).

Every working copy Syre makes for an agent is a **checkout**: a local clone of the
machine's own repository of the repo, in one layout under the machine's work root. There
are no `git worktree`s of the user's repositories any more, so no branch is ever locked by
Syre, and nothing Syre keeps (branches, snapshot refs, decision checkpoints) lives in the
user's repository until delivery puts it there.

## The layout

The work root is syred's first allowed root, else `~/src`. Under it, in a dot directory
checkout discovery skips:

| Path | What |
|---|---|
| `<root>/.syre/checkouts/<sid>/<repo>` | A working checkout. `<sid>` is the issue's sid for an issue's run (one directory holds every repo of the issue; it is the issue chat's cwd), else the task's sid (a single-repo PTY task with a branch, `<task sid>-m<n>` for a migrated one), else a forked chat's sid. |
| `<root>/.syre/clones/<repo id>` | The machine's clone of a repo it has no checkout of (fetched before use). Checkouts of such a repo are cloned from it. |
| `<root>/.syre/linked/<repo id>/<path>` | The files `.syre/checkout.toml` links into the repo's checkouts when the machine has no checkout of the repo to take them from; shared by all of them. |
| `<root>/.syre/pipelines/<run sid>/<repo>` | A pipeline run's detached checkout, removed when the run ends. |

Clones and linked files are keyed by the hub's repo id (`TaskRepoBinding.RepoID`, a
pipeline run's and a restore's `repo_id`), never by the repo's name: two projects may
each have a repo named `api`, and one shared clone would hand one project's run, and its
delivery, the other's history. A binding without a repo id has no clone (syred refuses
it) and no shared linked folder (a plain task in the person's own checkout links from
that checkout only). The checkout itself stays `<sid>/<repo name>`: one issue, task or
chat never binds two repos of the same name.

`gitutil.SplitCheckoutPath` is the one test of "a checkout's directory in the layout";
anything that removes a checkout (`RemoveCheckout`, the `git.checkout.cleanup` message,
a migration's undo) refuses every other path.

## A checkout is a local clone

`gitutil.CreateCheckout` makes one from a source repository (the user's checkout of the
repo when the hub knows the machine has one, else the clone under `.syre/clones`):

1. `git clone --no-checkout --origin syre-local <source> <path>`. A path (not a
   `file://` URL) makes git clone locally: the object store is hardlinked, which costs
   next to nothing, survives a `gc` in the source and works on every OS. When the work
   root is on another filesystem git copies instead (an explicit `--local` would fail).
2. The source's remotes are copied (URL, push URLs), with their remote-tracking branches
   and default branch fetched from the source (no network), and the source's own
   `credential.helper`, `user.name`, `user.email`, `core.autocrlf` and `core.eol`. So the
   checkout fetches and pushes as the user's checkout does, and a hosted repo's checkout
   authenticates as the machine. `syre-local` points back at the source; it is never the
   primary remote (`primaryRemote` skips it).
3. Where it starts: an exact commit (a migration, a fork, a pipeline run); else the
   source's branch when it has the task's branch; else the base branch (the source's, else
   its primary remote's, else the source's HEAD). Blocker branches (`stack_on`) not merged
   into the base are stacked as before: one is the start, two or more are merged in order
   (a conflict is a `*StackConflictError` and nothing is left). A blocker's branch is the
   source's, else the branch of the blocker's own checkout next to this one (its work not
   delivered yet), else the remote's.
4. `git checkout -B <branch> <start>` (detached when there is no branch).

The clone is a repository of its own: the user can have the same branch checked out in
their checkout while Syre works on it, switch branches freely, and run `git gc`. Turn
snapshots and decision checkpoints (`refs/syre/*`) are written in the checkout and go
with it.

`gitutil.RemoveCheckout(path, keepBranch)` removes one: with `keepBranch` (the hub's
cleanup of a done or expired issue, a fan-out cleanup) the checkout's branch is first
pushed to its source, so its commits outlive it; when the
source has that branch with commits of its own the checkout is left and the error says
so. Its `refs/syre/*` are deleted, the directory removed, and the `<sid>` directory too
once empty. Undoing a failed launch or migration does not keep the branch.

## Delivery through syre-local

`gitutil.MergeBranch` on a checkout Syre made (`IsManagedCheckout`: a clone with
`syre-local` whose top directory is in the layout):

- **Auto-commit** of what the run left uncommitted is allowed there, and only there (it
  used to require `.syre-worktrees`, so an issue's checkout could never auto-commit). In
  the user's own checkout Approve still never commits or pushes.
- The merge is made in an ephemeral detached worktree **of the checkout** (the
  temp-merge-dir guarantee: always removed, the user's checkout never touched).
- `direct` with a remote: fetch the target from the remote in the checkout, merge, push
  to the remote from the temp worktree (one retry on a non-fast-forward), then bring the
  merge into the source through `syre-local` (a push to a transfer ref
  `refs/syre/delivery/<sid>`, dropped after) to update the source's copy of the remote's
  branch and fast-forward its local target branch when it is not checked out (`LocalBehind`
  when it is).
- `direct` without a remote: fetch the source's target branch through `syre-local`, merge
  onto it, bring the merge into the source, then as before: advance the branch, or
  fast-forward the clean checkout it is checked out in, or leave it on
  `syre/merged/<sid>` when that checkout is dirty. No network at all.
- PR modes push the branch from the checkout to its remote, as before.

## Checkout prep: `.syre/checkout.toml`

```toml
prepare = ".syre/prepare.sh"            # a script in the repo, run once in a new checkout
linked = [".env", "config/local.toml"]  # ignored files shared with the machine's checkout
```

`internal/worker/checkout` prepares every new working checkout (an issue's or a task's run,
a fork's; not a reused one, not a pipeline run) after it is made and before the agent
starts:

- **Read from the base commit**, `git show <base>:.syre/checkout.toml` (the checkout's
  base after stacking, as the pipeline gate reads `.syre/pipeline.toml`), never from the
  working tree; the script too is taken from the base commit, written to a private temp
  file and run. An agent's edits change nothing about how its checkout, or the next one,
  is prepared. A commit without the file needs no prep.
- **Strict parser**: unknown keys are refused; every path is relative, has no `..`, is
  not under `.git`, and is a file, not a pattern; duplicates are refused. No `.agents/`
  fallback.
- **linked**: each path must be ignored by git (`git check-ignore`) and not tracked
  (`git ls-files`): a linked file can never be committed or snapshotted. Its source is the
  machine's checkout's copy when the machine has a checkout of the repo with that file,
  else `<root>/.syre/linked/<repo id>/<path>`, created empty on demand. It is linked with a
  symlink on Linux and macOS; on Windows with a symlink when the process may make one
  (Developer Mode or the privilege), else a hard link for a file (same volume). When
  neither works the prep fails with what to do. **Never a silent copy.** A path through a
  symlink the repo carries is refused, so a link cannot land outside the checkout.
- **prepare** runs after the links, in the checkout, with `SYRE_REPO_ROOT` (the source),
  `SYRE_CHECKOUT`, `SYRE_BRANCH` and `SYRE_ISSUE`; a 30 s timeout kills its process
  group. The interpreter follows the script: PowerShell for `.ps1`, `cmd` for
  `.cmd`/`.bat` on Windows, else a POSIX shell (Git Bash on Windows; the `#!` line on Linux
  and macOS). Its output is redacted and capped (16 KiB).
- **The record**: `TaskCheckout.prep` (`protocol.CheckoutPrep`: the base, the linked files
  with their source and link kind, the script's exit, duration, timeout and output) is
  stored with the task's checkouts.
- **A failure fails the dispatch** with a digest (`failure.category = "prepare"`, the
  script's last output lines), the checkout is removed, and the agent never starts in a
  half-prepared checkout. The `prepare` category's recovery ladder escalates to Decisions:
  a retry fails the same way until the repo or the machine is fixed. The web app shows the
  escalated issue in Decisions as a checkout-prep card with the redacted output (retry it
  once fixed, or open it in Plan), the same note on the issue in Plan, and a run's prep
  record (base, linked files with their kind, the script's exit, time and output).

## Restored checkouts (migration, machine switch, fork, epic)

`snapshot.restore` (mode `checkout`, `internal/worker/snapshot`) makes a checkout of a
snapshot the hub's shadow repo holds: the bundle goes into the machine's repository of the
repo, then `<root>/.syre/checkouts/<dir>/<repo>` is a local clone of it on the given branch
at the snapshot's HEAD with its uncommitted work uncommitted again (`gitutil.CheckoutSnapshot`),
prepared like any new checkout. `<dir>` is the issue's sid for an issue's chat (where its
bindings find it), a chat's id for a dispatched chat with a repo, `<task sid>-m<n>` for a
migrated single-repo session, a fork's or a switched direct chat's sid, an epic's sid for
its final gate. A checkout Syre made there before is reused (`gitutil.ReuseCheckoutForSnapshot`):
its uncommitted files are stashed, the snapshot fetched through `syre-local`, its branch moved
to it unless it has commits the snapshot lacks. Every repo of a restore is made, or none;
mode `remove` removes only a checkout in this machine's layout. See
[snapshots.md](snapshots.md) and [transfer-channel.md](transfer-channel.md#task-migration-syr-m7hz5).

An epic's child starts from the epic's integration branch (`TaskRepoBinding.Start`,
[epic-consolidator.md](epic-consolidator.md)): its bundle is fetched into the source
repository and the checkout made at its tip instead of the base branch.

## What the user deletes

Nothing migrates the old layouts. After upgrading, remove what they left (with no task
running): every `<repo>/.syre-worktrees/` (and `git -C <repo> worktree prune`), and every
`<work root>/.syre/issues/`. Their branches stay in the repositories. The clones and
linked folders named after a repo (`<work root>/.syre/clones/<repo name>`,
`<work root>/.syre/linked/<repo name>`) are no longer read: delete them (move any
linked file you keep into `.syre/linked/<repo id>`).
