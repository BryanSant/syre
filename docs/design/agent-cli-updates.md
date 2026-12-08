# Agent CLI updates

Syre keeps the coding-agent CLIs on its machines (claude, codex, copilot, grok, agy, muse,
opencode, kiro, pi) current, deterministically and without interrupting work. It is **off until the user turns
it on** (`agent_update.enabled`): it runs installers that fetch the latest release on every
machine. This is separate from Syre's own self-update (`self-update.md`).

## Decisions

- **Never under a running agent.** An update replaces files a running CLI has loaded:
  Windows refuses to replace a running executable, and elsewhere a running Node CLI ends up
  loading files of two versions. So an update runs only while nothing on the machine runs
  that agent, and it never stops a session to make room. No drain, no force.
- **Only through the installer that owns the binary.** Syre upgrades the install that is on
  `PATH`, through what put it there. It never installs a second copy elsewhere and never
  installs a package it hasn't named for that agent.
- **One machine at a time, stop at the first failure.** A broken release reaches one
  machine, not the fleet.

## The hub (`internal/controller/agent_update.go`)

- Every `interval_hours` (default 6, and 2 minutes after the hub starts) the hub queues each
  connected (machine, agent) pair as `waiting`. `POST /api/agent-updates/apply` queues now
  (optionally one machine or one agent).
- `advance` (every 5 s) starts a waiting pair when the hub sees no working or
  decision-blocked chat and no running task of that agent there, no other update of that
  agent runs anywhere in the fleet, and no other update runs on that machine. It sends
  `worker.agent_update {agent}`.
- A waiting pair does not close placement: work keeps landing on the machine, and the
  update waits for an idle moment. Only while an update runs does `schedulingWorkers` drop
  that agent from that machine (other agents carry on).
- Replies (`worker.agent_update.status`):
  - `busy`: the machine saw the agent in use and changed nothing; the pair waits again and
    is not asked for 5 minutes.
  - `updated` / `up_to_date`: done; facts refresh records the version.
  - `unsupported`: the machine won't update this install (and says why).
  - `failed`: the installer failed or the health check did. The agent's rollout is
    **held**: the other machines' waiting entries say "Held: claude update failed on
    devbox" and are not started. The scheduled check leaves the hold; only an explicit
    apply lifts it.
- An update with no reply within 6 minutes fails (and holds) if the machine is still
  connected, and goes back to waiting if it disconnected.

## The machine (`internal/worker/daemon_agent_update.go`)

1. **Known agents only.** `agentUpdateSpecs` lists the agents and, per agent, the npm
   packages that install it, its own update command, or that it keeps itself current.
   Anything else is refused. The packages come from each agent's releases, never a guess:
   opencode is npm `opencode-ai`, pi is `@earendil-works/pi-coding-agent`, and kiro-cli has
   none (it isn't on npm; the npm package called `kiro-cli` is someone else's).
2. **Detect the installer** from the binary on `PATH`, resolved through links:
   | Install | Upgrade |
   |---|---|
   | Homebrew formula or cask (`…/Cellar/<f>/…`, `…/Caskroom/<c>/…`) | `brew upgrade [--cask] <name>` with that prefix's brew |
   | mise (`…/mise/installs/<tool>/…`) | `mise upgrade <tool>` |
   | npm (`<prefix>/lib/node_modules/<pkg>`, or a Windows shim `claude.cmd` naming `node_modules\<pkg>`) | `npm install -g --prefix <prefix> <pkg>@latest`, with the prefix's own npm when it has one; only when `<pkg>` is the agent's named package |
   | pnpm / bun global | `pnpm add -g` / `bun add -g <pkg>@latest` |
   | native claude, agy, muse, kiro | `<cli> update` (kiro: `kiro-cli update`, which says what to run when deb, rpm or the desktop app owns the install) |
   | native opencode | `opencode upgrade` (it finds its own install method; one it can't tell asks interactively and fails with no terminal) |
   | native pi | `pi update --self` |
   | npm `@mariozechner/pi-coding-agent` (pi before 1.0, deprecated at 0.73) | left alone, reported with the package to install instead (`@earendil-works/pi-coding-agent`) |
   | native copilot, grok | left alone: copilot updates itself on its next start; grok updates itself on its channel (stable, or 2.0 "unified"), which `@latest` of any package would not respect |
   | a Windows install seen from WSL (`/mnt/<drive>/…`) | left alone: update it from Windows |
3. **Claim the agent.** `agentUpdater` refuses the update while a launch of the agent is
   starting, and from then on refuses chat opens (`chat.ManagerOptions.LaunchGate`) and task
   starts (`Runner.SetLaunchGate`) of that agent with a retryable "being updated" error. A
   launch holds its claim until its session is registered, so the next check sees it.
4. **Check in use**: an open chat or a turn of the agent, a task running it, or any process
   of its CLI on the machine (Syre's or the user's own terminal). Any of them: reply `busy`.
5. **Run the upgrade** (5-minute timeout), then the **health check**: the CLI must still
   answer `--version`. No version is `failed`, not `up_to_date`.

## Supply chain

The update trusts the same channel the user installed from: the npm registry over TLS,
Homebrew's bottles and cask checksums, mise's backends, or the vendor's self-updater.
Syre adds no verification of its own (npm global installs have no lockfile), so it narrows
what can be installed instead: only the named package for the agent, only into the prefix
that already holds it, never a guessed fallback. `brew upgrade` may also upgrade the
formula's dependencies (node, for npm-installed agents sharing Homebrew's node).

## Not yet decided

- **Pinning.** Every method installs the latest release. Pinning a version (or a channel)
  per agent, and per-machine or per-agent opt-in, need a policy surface (`provider_policy`
  has none for versions today).
- **Rollback.** A failed health check holds the rollout but does not restore the previous
  version; reinstalling one is manager-specific (`npm i -g pkg@<old>`, no general brew
  equivalent).
- **UI.** The hub serves `GET /api/agent-updates`, `POST /api/agent-updates/apply`,
  `PUT /api/agent-updates/settings` and broadcasts `agent_update.status`; the web app has no
  screen for them yet.

## Observed sessions

A new CLI version can change its on-disk session formats, which the observer reads
(`internal/worker/observe`, formats by version in `docs/research/agent-cli-capabilities.md`).
An update shows up there as a version change in the machine's facts; the observer sources
parse what they find, so a format change surfaces as an observer test against the new
version's files, not as an update failure.
