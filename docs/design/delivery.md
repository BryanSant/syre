# Review and Delivery Modes (SYR-H50YW)

The Plan board is private between the user and their agents:

- **Review** means the agent finished work with git changes and is asking for sign-off.
- **Request changes** sends the note, with the inline comments compiled into one message, back to the agent as the next turn of the work's chat (resumed when dormant); only a terminal session's task is steered while it runs or gets a follow-up session in the same checkout. The agent keeps working on the same branch ([review.md](review.md)).
- **Approve** accepts the work and runs the repository's configured delivery mode.

## Delivery Modes

| Mode | Value | Behavior |
|---|---|---|
| **Direct** | `direct` | Approve merges the task branch into the default branch on the owning daemon (using the configured merge style) inside an ephemeral detached worktree and pushes if a remote exists (local-only merge when there is no remote). Merge conflicts abort cleanly in the temp worktree, remove it, and send the task back to the agent with a Request-changes note listing the conflicting files. |
| **PR/MR + merge on approve** | `pr_merge` | When the task enters Review, the hub pushes the branch and opens a PR/MR (title from the task, body with the agent's summary and acceptance list) so CI/bots can run before sign-off. Approve merges the PR/MR through the forge with `WhenChecksPass=true` (falling back to an allowed merge method if the chosen one is disallowed by the repository). |
| **Approve opens PR/MR** | `pr_open` | Nothing is pushed before Approve. Approve pushes the branch (to the user's fork when upstream `CanPush` is false) and opens the PR/MR; the task shows **Delivered: PR open** and the hub tracks PR state periodically (`GetPR`) until merged or closed. |
| **Keep branch only** | `keep_branch` | Approve marks the work accepted and keeps the task branch as-is. |

For modes with an open PR/MR (`pr_merge`, `pr_open`):
- Without a forge adapter or credential for the host, the hub pushes the branch and shows a Compare URL so the user can open the PR/MR by hand.
- The hub polls `ReviewComments` on open PRs/MRs and delivers new change-request comments to the agent as a Request-changes note, deduplicated persistently by comment ID (`review_seen_comments`).

## Checkout Safety & Git Identity Guarantees

Direct delivery and plain-git helpers never disturb the user's own checkout. A task's work
is in a checkout Syre made ([checkouts.md](checkouts.md)): a local clone of the user's
checkout of the repo (or of the machine's clone of it) at
`<work root>/.syre/checkouts/<sid>/<repo>`, with a `syre-local` remote back to that
repository, its *source*. The merge is made in the checkout; the source takes it through
`syre-local`, so a local delivery never needs the network and no branch of the user's is
locked by Syre.

- **Isolated temp worktree**: Every direct merge (`squash`, `merge`, or `rebase`) runs inside an ephemeral detached worktree of the checkout (`git worktree add --detach`) under `/var/tmp` (or `os.TempDir()` on Windows) and always removes it (`git worktree remove --force`) on exit, including on conflict or error.
- **Direct merge with a remote**: Fetches `<remote>/<target>` in the checkout, merges/rebases in the temp worktree, and pushes `HEAD:refs/heads/<target>` to the remote without `--force` (on a non-fast-forward rejection, re-fetches and retries once before reporting an error). The merge is then brought into the source through `syre-local` (a push to a transfer ref, dropped after): the source's `refs/remotes/<remote>/<target>` is updated, and its local `refs/heads/<target>` with `git update-ref` (guarded by the old SHA, fast-forward only) only if `<target>` is not checked out in any of its worktrees; if it is checked out (for example, in the user's primary checkout), Syre leaves it untouched and reports `"pushed to <remote>/<target>; your local <target> is behind — pull when ready"`.
- **Direct merge without a remote (local-only)**: Fetches the source's `<target>` through `syre-local` and merges onto it in the temp worktree, then brings the merge into the source. If `<target>` is not checked out anywhere, advances `refs/heads/<target>` with `git update-ref <new> <old>`. If `<target>` is checked out in a clean worktree, fast-forwards it in place with `git merge --ff-only`. If that worktree has uncommitted changes, Syre does not touch it: it leaves the merged commit on `syre/merged/<task-sid>` and reports `"<target> is checked out with uncommitted changes; the merge is ready on branch syre/merged/<sid> — fast-forward <target> when you're ready"`.
- **No auto-commit outside Syre's checkouts**: Auto-committing what the run left uncommitted is permitted only inside a checkout Syre made (`gitutil.IsManagedCheckout`: a clone with `syre-local` whose top directory is `<work root>/.syre/checkouts/<sid>/<repo>`). If a task ran directly in the user's own checkout, Approve never commits or pushes automatically and reports that the changes must be committed manually.
- **Provenance trailers**: the commits delivery makes (a direct merge's squash or merge commit, the work a run left uncommitted in Syre's checkout auto-committed before a merge or push) end with `Syre-Issue: <issue sid>` and `Syre-Chat: <chat sid>`, unless the repo opted out (`PUT /api/provenance/repos/{repo}/settings {"trailers": false}`); Agent Blame finds rebased or amended copies by them ([provenance.md](provenance.md#trailers)).
- **No invented commit identity**: Commits use the repository/user git configuration (`user.name` and `user.email`). If either is unset on the owning machine, Syre refuses to commit and instructs the user to configure `user.name` and `user.email` on that machine.

## Repos the hub hosts

A repo hosted by Syre ([githost.md](githost.md)) delivers `direct` (or `keep_branch`):
the merge is pushed to the hub. `pr_merge` and `pr_open` need a forge, so they are
refused when set on a hosted repo, and a project's or the fleet's PR mode resolves to
`direct` for it. Its review is Syre's Review panel.

## Defaults & Overrides

- **Default delivery mode**: `pr_merge` when the repository has a remote; `direct` (local-only) when there is no remote.
- **Merge style**: `squash` (default), `merge`, or `rebase`.
- **Override hierarchy**: Repo override (`PATCH /api/repos/{id}`, in Projects & repos) → Project override (`PATCH /api/projects/{id}`, in Projects & repos) → Global default (`PUT /api/settings`, in Settings → Delivery Defaults) → Automatic default.

## Review Panel & Auditability

- `GET /api/tasks/{id}/delivery` computes the delivery preview so the Plan review panel always states what Approve will do (for example, `Approve → squash-merge into main and push`, `Approve → merge PR #12 (squash) when checks pass`, or `Approve → push to fork and open a PR against upstream`).
- All review decisions and delivery outcomes are recorded on the task timeline (`review` and `delivery` events, preserved by retention) and in the fleet audit log (`task.review`, `task.deliver`).

## Stacked Issues and Delivery

Dependent issues stack on unmerged blocker branches (see [work.md](work.md) *Repo registry and bindings*). When a blocker is delivered (merged into the base branch):

- **In-progress dependents keep working**: merging a blocker into `base` never disturbs a running dependent's worktree or branch.
- **Retargeting on dependent delivery**: when the dependent is delivered after its blockers have merged into `base`, the hub passes the dependent worktree's recorded `base_sha` (`stack_base_sha`) to the owning daemon:
  - **Direct delivery (`direct`)**: inside the ephemeral merge worktree, `syred` runs `git rebase --onto <base> <stack_base_sha>` to replay only the dependent's own commits onto `base` before applying the configured merge style (`squash`, `merge`, or `rebase`). This avoids duplicate commits or spurious conflicts when the blocker was squash-merged. Any rebase conflict aborts cleanly and sends a Request-changes note listing the conflicting files back to the agent.
  - **PR/MR delivery (`pr_merge`, `pr_open`)**: when pushing the dependent's branch after its blockers have merged, `syred` fetches `base`, runs `git rebase --onto <remote>/<base> <stack_base_sha>`, and pushes with `--force-with-lease` before opening or updating the PR against `base`.
- **Follow-up scope**:
  - **Forge-side PR base retargeting**: if a dependent PR is opened targeting a blocker's branch before the blocker merges, automatically retargeting that open PR's base branch on the forge requires adding `UpdatePRBase` to `forge.Client` (GitHub, GitLab, and Forgejo adapters).
  - **Multi-repo issue delivery**: `deliverApproved` currently delivers a single task repo (`Task.RepoID` / `EffectiveDir`); delivering stacked multi-repo issues across all `Task.Worktrees` is tracked separately.
