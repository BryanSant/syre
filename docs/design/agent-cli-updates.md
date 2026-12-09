# Agent CLI updates

Syre keeps the coding-agent CLIs on its machines (claude, codex, copilot, grok, agy, muse,
opencode, kiro, pi) current, deterministically and without interrupting work. It is **on
by default**: an unset `agent_update.enabled` means on, and only `false` turns it off. This
is separate from Syre's own self-update (`self-update.md`).

## Decisions

- **Aggressive and automatic.** There is no "apply now" button and no gate: a release
  reaches every machine as soon as a check finds it. The way to keep a version is to **pin**
  the agent, ahead of time.
- **Never under a running agent.** An update replaces files a running CLI has loaded:
  Windows refuses to replace a running executable, and elsewhere a running Node CLI ends up
  loading files of two versions. So an update runs only while nothing on the machine runs
  that agent, and it never stops a session to make room. No drain, no force.
- **Only through the installer that owns the binary.** Syre upgrades the install that is on
  `PATH`, through what put it there (its own update command, its official installer,
  Homebrew, mise, npm, pnpm or bun). It never installs a second copy elsewhere and never
  installs a package it hasn't named for that agent.
- **One machine at a time.** At most one update of an agent runs in the fleet, and one
  update runs per machine.
- **Exactly one last known good (LKG) per agent, managed by syred.** Before an update the
  machine keeps the install that works; when the new version fails its health check, it
  puts that one back, pins the agent to it there, and says so (`rolled_back`). Versions
  never stack up.

## Pins

A pin is per agent, `protocol.AgentPins` (`{"claude": "", "codex": "0.171.0"}`):

- `""` holds whatever version is installed: the agent is never queued.
- a version holds exactly that version: when the machine runs another one, it is queued
  to install that version (the update request carries `version`). An install that can't
  install a given version answers `unsupported` and changes nothing.
- an agent absent is not pinned: it follows the latest release.

Fleet-wide pins are the setting `agent_update.pin` (a JSON object), through
`PUT /api/agent-updates/settings` (`{enabled, interval_hours, pin}`; the PUT takes the whole
object). A machine's pins are its policy's `agent_update_pin`
(`protocol.MachinePolicy.AgentUpdatePin`, `PUT /api/workers/{id}/policy`), audited as
`machine.policy`. A machine's pin of an agent **replaces** the fleet's there. The hub refuses
(400) an agent outside `protocol.AgentCLIs` and a version that isn't one
(`protocol.ValidPinVersion`: `v?` then a digit, then letters, digits and `.+_-`, at most 64
characters), so a pin can never carry shell text into an installer.

**A pinned agent's own self-updater is off in the sessions syred launches.** The hub pushes
the pins in force on a machine (fleet with the machine's over them) with its directives
(`WorkerDirectivesPayload.AgentPins`); `internal/worker/agentpin` holds them, and every
launch path (tasks in `runner.go`, chat engines in `chat.StartProc` and `ccExecLaunch`) adds
the agent's switch while it is pinned:

| Agent | Switch | Source |
|---|---|---|
| claude | `DISABLE_AUTOUPDATER=1` (keeps `claude update` / `claude install` working) | code.claude.com/docs/en/setup |
| muse | `MUSE_NO_AUTO_UPDATE=1` | the launcher script |
| grok | `GROK_DISABLE_AUTOUPDATER=1` | grok's bundled user guide, "Update Check Suppression" |
| opencode | `OPENCODE_DISABLE_AUTOUPDATE=1` | opencode's environment variables |
| copilot | `--no-auto-update` | `copilot --help` |
| codex | `-c check_for_update_on_startup=false` | codex's config key, through its generic `-c` override |
| agy, kiro | none trusted (only undocumented strings in their binaries) | |
| pi | none needed (no self-updater) | |

The env switches that don't change which version runs (claude, muse, grok, opencode) are
also on every probe syred makes (`--version`, `--help`), pinned or not, so a probe never
starts an update. copilot's flag also makes copilot run the version of its own binary
instead of a newer one in its package cache, so it applies only while pinned; probes of a
pinned agent use it too, so they see the version a session would run.

## Settings

- `agent_update.enabled`: on unless it holds `false`. Off stops queuing; pins still apply.
- `agent_update.interval_hours`: 1 to 168, default 6.
- `agent_update.pin`: the fleet-wide pins.
- In the web app, Settings → Agent updates has the fleet switch, the interval, and a pin
  picker per agent (Auto-update, Hold installed version, Pin to version), with each
  machine's state under its agent. A machine's policy editor (Advanced overrides) has the
  same picker per agent, where "Fleet setting" is unpinned.

## The hub (`internal/controller/agent_update.go`)

- Every `interval_hours` (default 6, and 2 minutes after the hub starts) the hub queues each
  connected (machine, agent) pair as `waiting`, unless its pin holds it. The version it
  checks against is the one the machine last reported in an update status, else its facts.
- A change to the fleet pins or a machine's policy pushes the pins to the machines,
  broadcasts `agent_update.status`, and queues at once just the pairs whose pin changed
  (unpinned: it updates; pinned to a version: it installs it). `advance` drops waiting pairs
  now held. An update already running finishes.
- `advance` (every 5 s) starts a waiting pair when the hub sees no working or
  decision-blocked chat and no running task of that agent there, no other update of that
  agent runs anywhere in the fleet, and no other update runs on that machine. It sends
  `worker.agent_update {agent, version}` and marks the pair `checking`.
- A waiting pair does not close placement: work keeps landing on the machine, and the
  update waits for an idle moment. While a pair is `checking` or `updating`,
  `schedulingWorkers` drops that agent from that machine (other agents carry on).
- Replies (`worker.agent_update.status`), each broadcast live:
  - `checking`, `updating`: progress.
  - `busy`: the machine saw the agent in use and changed nothing; the pair waits again and
    is not asked for 5 minutes.
  - `updated` / `up_to_date` / `pinned` (at its pinned version): done; facts refresh records
    the version.
  - `unsupported`: the machine won't update this install, or can't install the pinned
    version (and says why).
  - `failed`: nothing to roll back to, or the rollback failed. Other machines carry on.
  - `rolled_back`: the hub pins the agent on that machine to the restored version (in its
    policy, audited, pushed to the machine), and the status keeps `rolled_back` in view
    with the reason until someone changes that pin.
- An update with no reply within 6 minutes fails if the machine is still connected, and
  goes back to waiting if it disconnected.
- `agent_update.status` and `GET /api/agent-updates` give each entry its `state`, `detail`,
  `version`, and the pin in force there (`pin_scope`: `fleet` or `machine`; `pin_version`).
  The web app's `AgentUpdateStore` follows the frames, so the status updates without a
  reload.

## The machine (`internal/worker/daemon_agent_update.go`, `agent_lkg.go`)

0. **Not on a test machine.** A daemon with `SYRE_DISABLE_AGENT_DISCOVERY` set (the Go tests,
   the e2e suite) runs none of the host's agent CLIs, so it updates none either: it replies
   `checking`, then `unsupported`, and changes nothing.
1. **Known agents only.** `agentUpdateSpecs` lists, per agent, the npm packages that install
   it, its own update command, its own command installing a given version, its official
   installer, and the pointer files beside it that select the version it runs. Anything else
   is refused.
2. **Detect the installer** from the binary on `PATH`, resolved through links:

   | Install | Update | Given version | LKG |
   |---|---|---|---|
   | Homebrew (`…/Cellar/<f>/…`, `…/Caskroom/<c>/…`) | `brew upgrade [--cask] <name>` | no | none |
   | mise (`…/mise/installs/<tool>/…`) | `mise upgrade <tool>` | no | none |
   | npm (`<prefix>/lib/node_modules/<pkg>`, or a Windows shim naming it) | `npm install -g --prefix <prefix> <pkg>@latest` | `<pkg>@<v>` | `npm pack <pkg>@<running>` tarball, reinstalled into the prefix |
   | pnpm / bun global | `add -g <pkg>@latest` | `<pkg>@<v>` | reinstall `<pkg>@<running>` |
   | native claude | `claude update` | `claude install <v>` | files |
   | native codex | `codex update` | installer with `CODEX_RELEASE=<v>` | files (Windows: reinstall the running version through the installer, its links are junctions) |
   | native copilot | `copilot update` | shell installer with `VERSION=<v>` (not on Windows: its installer defers to winget) | files |
   | native grok | `grok update` | `grok update --version <v>` | files |
   | native agy | `agy update` | no | files |
   | native muse | the launcher with `MUSE_LAUNCHER_INSTALL=1` (muse has no update command) | no | files |
   | native opencode | `opencode upgrade` | `opencode upgrade <v>` | files |
   | native kiro | `kiro-cli update` | shell installer `--version <v> --force` | files |
   | native pi | `pi update self` | no | files |
   | npm `@mariozechner/pi-coding-agent` (pi before 1.0) | left alone, reported with the package to install instead | | |
   | a Windows install seen from WSL (`/mnt/<drive>/…`) | left alone: update it from Windows | | |

   An agent with no update command of its own falls back to its official installer
   (`curl -fsSL <url> | bash`, the URL and arguments passed as positional parameters; on
   Windows the PowerShell installer). Installers: claude `claude.ai/install.sh|ps1` (version
   as its argument), codex `chatgpt.com/codex/install.sh|ps1` (`CODEX_RELEASE`,
   `CODEX_NON_INTERACTIVE=1`), copilot `gh.io/copilot-install` (`VERSION`), kiro
   `cli.kiro.dev/install` (`--version`), grok `x.ai/cli/install.sh|ps1`, agy
   `antigravity.google/cli/install.sh|ps1`, muse `dev.meta.ai/install.sh`, opencode
   `opencode.ai/install`.
3. **Claim the agent.** `agentUpdater` refuses the update while a launch of the agent is
   starting, and from then on refuses chat opens and task starts of that agent with a
   retryable "being updated" error.
4. **Check in use**: an open chat or a turn of the agent, a task running it, or any process
   of its CLI on the machine. Any of them: reply `busy`.
5. **Pinned version already there**: reply `pinned`, change nothing.
6. **Keep the LKG** under `<syre state>/agent-lkg/<agent>/` (built in `<agent>.new`, then
   renamed over the previous one: exactly one per agent; `lkg.json` says what it holds). For
   a native install (files):
   - every symbolic link on the way from the binary on `PATH` to what it runs, in any path
     component (claude `~/.local/bin/claude -> versions/<v>`; grok `~/.local/bin/grok ->
     ~/.grok/bin/grok -> downloads/grok-<v>`; codex `~/.local/bin/codex` and
     `standalone/current -> releases/<v>-<triple>`; pi `~/.local/bin/pi -> ~/.pi/agent/bin/pi`),
     kept as its target;
   - the file or directory each link names (or the binary itself when no link leads
     anywhere): a release directory as a tree of hard links, a file whose name carries the
     running version (claude's `versions/<v>`, grok's `grok-<v>`, muse's `muse-bin-<v>`) as a
     hard link, anything else as a copy (hard links fall back to copies across volumes);
   - the agent's pointer files: codex `selection-history`, muse `.muse-version`,
     `.muse-release-info.json` and `muse-bin-<v>`, pi `install/current-version` and the
     release it names.

   Only paths under the user's home are kept: a system link (`/bin -> usr/bin`) is followed,
   never kept. Syre never deletes the agent's own version directories; a hard link keeps the
   old release alive when the agent's own pruning (claude keeps the two newest, codex the
   current and previous, muse deletes every other `muse-bin-*`, pi every other release)
   removes it. A failure to keep the LKG fails the update before anything changes.
7. **Run the update** (5-minute timeout), then the **health check**: the CLI must report a
   version (`--version`) and answer `--help`, a launch with no network, so a broken download
   or a Node too old for the release fails here.
   - Healthy: drop the LKG (the new version is the next one kept); reply `updated`,
     `up_to_date` or `pinned` (a pin install that ends at another version is `failed`).
   - The installer failed and the CLI still runs the version it did: `failed`, nothing to
     roll back.
   - Broken: restore the LKG (files first, then links, each by an atomic rename; npm
     reinstalls the tarball), pin the agent locally at once, check health again, and reply
     `rolled_back` with the restored version and the reason. A restore that fails, or a
     restored install that fails its check, is `failed` with both reasons. An install with
     no LKG (Homebrew, mise) is `failed` saying there is no rollback.
8. On Windows nothing is swapped while the agent runs (step 4), and every replacement is a
   rename in the destination's own directory.

## Installing (`internal/worker/daemon_agent_install.go`)

The Add Agent wizard installs an agent's CLI on a machine that lacks it
(`worker.agent_install` → `worker.agent_install.status`). An installed CLI is never
installed again (`present`); updates keep it current from then on. The install is the
agent's official installer from the table above, run without a terminal, else its npm
package when npm is on `PATH`:

- pi always installs from npm (`npm install -g --ignore-scripts
  @earendil-works/pi-coding-agent`, its own advice): its installers prompt even without a
  terminal.
- Windows: copilot and opencode install from npm (their installers are Unix-only); muse
  and kiro are `unsupported` with "install it in WSL".

After it runs, syred re-reads the login shell's PATH (the registry's on Windows), finds the
CLI, checks `--version`, and sends `worker.agents` (the hello's agent lists), so the hub
detects its sign-in and the agent joins the pickers without a reconnect.

## Supply chain

The update trusts the same channel the user installed from: the npm registry over TLS,
Homebrew's bottles and cask checksums, mise's backends, the vendor's self-updater or the
vendor's installer over HTTPS. Syre adds no verification of its own, so it narrows what can
be installed instead: only the named package for the agent, only into the prefix that
already holds it, only the vendor's own installer URL, never a guessed fallback, and a
pinned version is validated before it reaches any command.

## Observed sessions

A new CLI version can change its on-disk session formats, which the observer reads
(`internal/worker/observe`, formats by version in `docs/research/agent-cli-capabilities.md`).
An update shows up there as a version change in the machine's facts; the observer sources
parse what they find, so a format change surfaces as an observer test against the new
version's files, not as an update failure.
