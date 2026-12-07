# Epic Consolidator (Multi-Machine Work Without Intermediate Git Pushes)

Status: proposed design (2026-12-03, SYR-SK5N6).

## Problem

When an epic or stacked chain of issues spans multiple machines in a Syre fleet:

1. **Pushing intermediate branches to `origin` is harmful.** Pushing half-finished issue branches to GitHub/GitLab triggers CI pipelines and webhooks, pollutes remote ref logs, and fails on protected or read-only remotes.
2. **A live distributed/virtual filesystem (FUSE/NFS/SSHFS) is the wrong abstraction.** Coding agents hammer the filesystem (`rg`, `go test`, `git status`, `npm`); network filesystems add latency, break file watchers, and introduce locking bugs. Every machine must always work on a **local native filesystem** (and on WSL, never `/mnt/<drive>`).
3. **Relying on LLMs to coordinate git sync wastes tokens and wall time.** Per `AGENTS.md`, if a reasoning model has to spend tokens remembering to bundle, copy, or merge branches across machines, Syre adds no value over a standalone CLI agent with a skill.

## Core Design: Deterministic Epic Consolidator

Every epic (or standalone stacked issue chain) has a **consolidator machine** owned and enforced in `syre` / `syred` Go code — completely invisible to dispatched agents.

```
                     ┌──────────────────────────────┐
                     │    Consolidator Machine      │
                     │  (e.g. bocabox — integration │
                     │   worktree, gate, 1x push)   │
                     └──────▲────────────────▲──────┘
            delta bundle    │                │  delta bundle
         (direct SSH/relay) │                │ (direct SSH/relay)
             ┌──────────────┴───┐        ┌───┴──────────────┐
             │  Worker Machine  │        │  Worker Machine  │
             │  (e.g. WSL box)  │        │ (e.g. bocabox-1) │
             │  local native FS │        │  local native FS │
             └──────────────────┘        └──────────────────┘
```

### 1. Consolidator Assignment (Deterministic, Zero LLM Plumbing)

- Add `consolidator_worker_id` to `issues` (set on epic issues; inherited by child issues).
- **Default selection (in hub placement code):**
  1. Explicit `hints.machine` on the epic, if set.
  2. Otherwise, the highest-scoring online worker with a local checkout of the epic's repo(s) and non-guest / highest gate capacity (e.g. `bocabox` over a constrained container or laptop).
  3. The Orchestrator may override the consolidator via `manage_work(action="update")` or `control`, but never has to manage git sync manually.

### 2. Fan-Out: Provisioning a Child Issue on Any Worker

When the scheduler dispatches child issue `T` to worker `W`:

- **Case A (`W == consolidator`):** A standard Syre checkout (a local clone, [checkouts.md](checkouts.md)) of the consolidator's checkout — zero network hop.
- **Case B (`W != consolidator`):** Before the agent process starts, the hub deterministically prepares `W`'s local native worktree:
  1. Ensure `W` has a local native checkout (or clone under `~/src/.syre/clones/<repo>`).
  2. Ask the consolidator to create a **delta git bundle** of the epic/base ref above the common `origin/<default>` commit (`git bundle create <out> <common>..<epic_branch>`, typically a few KB).
  3. Ship the bundle `consolidator → W` via `Hub.MoveRepoState` (`direct SSH → hub relay`, never pushing to `origin`; SYR-RQQSE).
  4. `W` fetches the bundle into its local checkout and makes the issue's checkout `~/src/.syre/checkouts/<sid>/<repo>` on native disk.
  5. Only now does `W` launch the agent. The agent sees a clean, up-to-date local checkout and spends 100% of its tokens on the engineering task.

### 3. Fan-In: Collecting Finished Work Back to the Consolidator

When child issue `T` completes on worker `W != consolidator` (and passes its issue-level `verify_cmd`):

1. `W` ensures all changes are committed on `syre/<issue_sid>` (or packs uncommitted WIP as a `worktree` zstd tarball if stopped mid-flight).
2. The hub calls `MoveRepoState(From: W, To: consolidator, Kind: bundle)` with a delta bundle of `base_sha..HEAD` (direct SSH → hub relay, zero remote push).
3. The consolidator unbundles into `refs/syre/issues/<issue_sid>` in its local checkout and advances/merges the epic integration branch (`syre/epic/<epic_sid>`):
   - Fast-forward or clean cherry-pick/merge happens deterministically in Go (`gitutil`).
   - Only if a genuine merge conflict occurs does Syre surface it to a conflict-resolution task on the consolidator.
4. Once `T` is safely landed on the consolidator, `W`'s temporary worktree can be cleaned up immediately.

### 4. Final Gate & Single Remote Push

- When all child issues of the epic reach `review` / `done`, the consolidator runs the epic/project **integration gate** (the repos' pipeline gate steps on the consolidated branch) on its own native filesystem.
- Only when ready for delivery (per project `delivery_mode`: PR or push) does the consolidator execute the **single `git push`** to `origin`.
- Intermediate issues never touch `origin`, never trigger redundant CI runs, and never leave orphaned remote branches.

### 5. Consolidator Failover / Reassignment

- If the consolidator goes offline while an epic is in flight:
  - In-progress child issues continue uninterrupted on their workers (they hold their own local commits).
  - Finished child issues wait to fan-in (`consolidation_pending`) until the consolidator returns, OR the hub/user reassigns `consolidator_worker_id` to another online machine — in which case each worker with uncollected commits fans-in its delta bundle to the new consolidator.

### 6. Non-Git Artifacts (`files` Transfer Kind)

- When an issue needs non-git outputs from another machine (e.g. a compiled binary, screenshot, or benchmark log), `MoveRepoState` with `Kind: "files"` (SYR-ZDB03) streams a zstd-compressed tarball over the same signed direct/relay channel without committing binaries to git.

## Implementation Phases

1. **Phase 1 (Done):** Native-FS enforcement on WSL (`SYR-DMKG0`), direct/relay-first transfer without remote pushes + local guest fast path (`SYR-RQQSE`), generic `files` transfer kind (`SYR-ZDB03`).
2. **Phase 2:** Add `consolidator_worker_id` to `issues` schema + deterministic consolidator selection on epic creation/dispatch.
3. **Phase 3:** Delta bundle fan-out in `provisionBindings` / scheduler dispatch when `worker != consolidator`, and automatic fan-in on issue completion.
4. **Phase 4:** Epic integration branch management, final gate execution on the consolidator, and consolidator failover/reassignment.
