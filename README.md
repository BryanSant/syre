# Syre (`syre.dev`)

**Single-binary, self-hosted distributed agent control plane.**

Syre cleanly decouples **LLM coordination** from **human observability** across physical hosts, VMs, and Podman/Docker containers:

- **Orchestrators** (Syre's built-in Orchestrator Chat or external LLMs via MCP stdio / Streamable HTTP) inspect capacity, dispatch parallel tasks, steer running agents, and retrieve concise structured completion payloads (exit code, git diff stats, final summary)—**never ingesting raw PTY stdout**.
- **Humans** get an IDE-style Angular 22 Zoneless Signals PWA embedded directly in the `syre` binary (`//go:embed`) with live on-demand `@xterm/xterm` terminals (Read-Only by default, explicit **Take Control / Interactive** toggle), structured telemetry drawers, and responsive mobile support.

---

## Architecture

- **`syre` (Central Controller / Hub):** Serves the embedded Angular 22 PWA, REST API, Browser WebSocket (`/ws/client`), Worker WebSocket (`/ws/worker`), MCP Server (stdio & Streamable HTTP `/mcp`), and built-in Orchestrator Chat (OpenAI-compatible, Anthropic, Gemini) backed by SQLite WAL (`modernc.org/sqlite` behind a swappable `store.Store` interface).
- **`syred` (Cross-Platform Worker Daemon):** Runs on Linux, macOS, Windows (ConPTY + Job Objects), and Podman/Docker containers using **outbound-only** WebSockets. Supports pluggable `AgentDriver` plugins (`claude`, `agy`, `grok`, `mock`), 512 KB local PTY ring buffers (zero idle network traffic), git worktree isolation, and **Full-Access ("YOLO") execution by default** with opt-in sandboxing (`--sandbox`, `--allowed-roots`). Resource guardrails keep agent work from locking up a machine without hoarding RAM: sessions share the machine down to a small survival reserve, and the newest is shed and requeued if it runs short ([docs/design/guardrails.md](docs/design/guardrails.md)).

---

## Install

Linux and macOS:

```bash
curl -fsSL https://syre.dev/install.sh | sh
```

Windows (PowerShell 5.1 or 7, no admin rights):

```powershell
irm https://syre.dev/install.ps1 | iex
```

(Until syre.dev's DNS is live, use `https://syre.web.app/install.sh` and `install.ps1`.)
Each reads the signed latest-release pointer, checks the release's `SHA256SUMS` against
its signature (JumpKick's release key, built into the installer) and the archive for your
OS and CPU against `SHA256SUMS`, and only then runs `syre setup`, which installs `syre` and `syred` for
your user, starts the hub and this machine's `syred` at logon and adds a Syre launcher to
your app menu, Spotlight or Start menu. It also puts `syre` on your PATH without admin
rights: a link in `~/.local/bin` or `~/bin` when one is on PATH, else a marked block in
your shell's startup files (bash, zsh, fish) that `syre uninstall` removes again; on
Windows, your user Path. After that Syre keeps itself up to date: the hub installs each
new release from syre.dev and then updates every machine's syred, letting busy machines
finish their work first ([docs/design/self-update.md](docs/design/self-update.md));
**Check for Updates…** is in the Syre menu (macOS), the tray icon and ⌘K. Running the
installer again also upgrades. Arguments go to `syre
setup`: `curl … | sh -s -- --no-open`, or on Windows
`& ([scriptblock]::Create((irm …/install.ps1))) --no-open`. `SYRE_VERSION=1.2.3` installs
that release, and `SYRE_NO_SETUP=1` installs the binaries only. The installers'
source is `hosting/public/` (the one copy; syre.dev serves it, and each GitHub release
carries it too).

## Quick Start

On a machine with Syre installed, one command starts everything and opens it:

```bash
syre open        # or just: syre
```

It starts the hub if it isn't running, starts this machine's `syred`, and opens Syre
already signed in. With the launcher `syre setup` installs, that is the Syre app: Syre in
its own window with its own Dock or taskbar icon, in the web engine your OS ships
(WKWebView on macOS, WebView2 on Windows, WebKitGTK on Linux), with native
notifications. Without it, or with `syre open --browser`, Syre opens in your default
browser. The sign-in link works only on this machine and expires in a minute;
`syre open --no-browser` prints it instead. Run it again; it brings Syre back up front.
Its log is `~/.syre/logs/open.log`. A bare `syre` in a terminal runs `syre open`;
`syre help` lists the commands.

To stop it again, for example before installing a new build:

```bash
syre stop          # this home's hub
syred stop         # this home's syred
syre stop --all    # both, including a syred you started by hand with syred run
```

They work the same whether you started the hub and syred by hand or `syre setup`'s logon
services run them: a service is stopped through launchd, systemd or Task Scheduler and
stays installed, and the next `syre open` or `syre serve` (or your next login) starts it
again. Only this home's processes are touched (`SYRE_HOME=/var/tmp/syre-dev syre stop`
stops that dev hub and nothing else), never another user's; with nothing running they
say "not running" and exit 0.

Everything per-user lives in the **Syre home**, `~/.syre` (`%USERPROFILE%\.syre` on
Windows): the hub's database, tokens file, secret key and `hub.toml`, the CLI's
credentials and `local-hub.json`, `syred.toml` and syred's state, and the logs. Nothing
needs a flag: the hub listens on `127.0.0.1:8420`, this machine only (Tailscale Serve
proxies to loopback), and for the LAN you set `listen_addr = ":8420"` in `~/.syre/hub.toml`
or run `syre setup --lan`. `--home <dir>` (on `syre` and `syred`) or `SYRE_HOME=<dir>` puts
the home elsewhere, for example a development hub:

```bash
SYRE_HOME=/var/tmp/syre-dev bin/syre serve   # /var/tmp/syre-dev/syre.db, hub.toml, ...
```

`syre` and `syred` each have their own home: the hub never passes its home on to the syred
it starts for this machine, so that dev hub keeps using the installed syred in `~/.syre`.
To give that syred another home too, set `syred_home` in `hub.toml` or `SYRED_HOME` (see
[docs/deploy.md](docs/deploy.md#the-syre-home)).

No path is ever taken relative to the working directory. An install from before the Syre
home (`~/Library/Application Support/syre`, `~/.config/syre`, `%APPDATA%\syre` and
`%LOCALAPPDATA%\syre`) moves into `~/.syre` the first time the new `syre` or `syred` runs;
each move is logged, nothing is overwritten, and a `README-syre-moved.txt` stays behind.

### 1. Build Controller & Worker (with Embedded PWA)

```bash
make all
```

Or run in development without authentication on localhost:

```bash
# Terminal 1: Start central controller
go run ./cmd/syre serve --no-auth

# Terminal 2: Start worker daemon with built-in mock driver
go run ./cmd/syred run --enable-mock-driver --controller ws://127.0.0.1:8420/ws/worker
```

Open `http://127.0.0.1:8420` in your browser.

### 2. Verify Worker Node Capabilities

```bash
./bin/syred doctor --enable-mock-driver
```

### 3. Production Authentication & Security

Start the controller with auth on (the default; or `--trust-tailscale-headers` behind
Tailscale Serve):

```bash
./bin/syre serve --public-url https://syre.tailnet.ts.net   # behind Tailscale Serve
./bin/syre serve --listen :8420                              # or: open to the LAN
```

Nobody copies a token to sign in. The hub prints one line, plus a QR code in a terminal:

```
Sign in: http://desk:8420/pair/7KQ2-M9TX (10 min)
```

Open it in a browser or scan it with your phone. Each browser, phone, CLI and MCP client
gets its own credential, listed in **Settings → Devices** (rename, revoke). A device stays
signed in while it is used at least every 90 days (a setting). For another link run
`syre pair` on the hub, or use **Add a device** in a signed-in browser. See
[docs/deploy.md](docs/deploy.md#1-signing-in) for the CLI, MCP clients and the recovery key.

Add machines from the PWA (**Add machine**). The hub's own machine and hosts in your
`~/.ssh/config` are added with one click. Any other machine joins with a one-time code:
**Add machine → Manual** shows a single command to run on it, for example

```bash
syred join https://syre.tailnet.ts.net ABCD-EFGH
```

The code works once, for 15 minutes. `syred join` trades it for the machine's own
credential (kept in `~/.syre`, readable only by you) and installs syred to start at
login; add run flags as needed (`--sandbox --allowed-roots /home/dev/repos`,
`--host-group fedora-main`, `--max-concurrent 4`) or `--foreground` to run it in the
terminal. Nobody copies a token: each machine has its own credential, which
**Fleet → Details → Revoke credential** cuts off immediately, and
`syre token rotate machines` (or **Settings → Security**) revokes for every machine
that joined by hand.

### 4. MCP Integration

- **Streamable HTTP:** In the web app, **Settings → Connect an MCP client** creates a
  credential for `/mcp` and shows ready-to-paste config (a `claude mcp add --transport http …`
  command and a JSON snippet).
- **Stdio Bridge:** Configure your local desktop/CLI orchestrator to run `syre mcp`. On the
  hub's machine it needs nothing else; elsewhere run `syre login https://hub:8420` once.

Available MCP tools: `fleet_status`, `backlog`, `manage_work`, `control`, `set_policy`, `reply`, `inspect`, `memory`, `request_override`, `ask_orchestrator`. The scheduling actions (explain, migrate, attempts, rules, ...) are listed in [docs/design/autopilot.md](docs/design/autopilot.md#scheduling-surface).

### 5. Built-in Orchestrator Chat Configuration

Set environment variables (or `[orchestrator]` in `hub.toml`):

```bash
# OpenAI / OpenRouter / xAI / Ollama / vLLM
export SYRE_LLM_PROVIDER=openai
export SYRE_LLM_MODEL=gpt-4o
export SYRE_LLM_API_KEY=...
# Optional for OpenRouter / Ollama / vLLM:
# export SYRE_LLM_BASE_URL=http://127.0.0.1:11434/v1

# Or Anthropic:
# export SYRE_LLM_PROVIDER=anthropic
# export SYRE_LLM_MODEL=claude-sonnet-4-20250514
# export ANTHROPIC_API_KEY=...

# Or Google Gemini:
# export SYRE_LLM_PROVIDER=gemini
# export SYRE_LLM_MODEL=gemini-2.5-pro
# export GEMINI_API_KEY=...
```

---

## Menu bar / tray icon

While the hub or syred runs, a crown sits in the macOS menu bar, the Windows notification
area or a Linux panel: Open Syre, Settings, Check for Updates…, each machine's load and
filled slots, and Quit (which stops the services so they don't restart). A machine that
only runs syred shows its own load and its hub link. `SYRE_NO_TRAY=1` turns it off.
See [docs/design/tray.md](docs/design/tray.md).

## Deployment Templates

See **[docs/deploy.md](docs/deploy.md)** for a full production guide: HTTPS via Tailscale Serve (or Caddy/Nginx), the controller as a systemd service, and workers under systemd, launchd, Podman Quadlet and Windows.

Service templates are provided under `deploy/`:
- `deploy/systemd/syre.service` & `deploy/systemd/syred.service`
- `deploy/quadlet/syred.container` (Podman Quadlet)
- `deploy/launchd/dev.syre.syred.plist` (macOS launchd)

## Releasing

Before pushing a `v*` tag (which triggers `.github/workflows/release.yml`):

1. CI is green on the commit you will tag, including the Playwright e2e job (it runs the
   subscription-only chat flow against the mock engine with no API key).
2. Run the manual **[pre-release walkthrough](docs/walkthrough.md)** against the real agent
   CLIs on a real machine with no API key, and record the sign-off in the release ticket or
   PR. A failed required step blocks the release.
3. Set both installers' floors to the new version: `RELEASE_FLOOR` in
   `hosting/public/install.sh` and `$ReleaseFloor` in `hosting/public/install.ps1` (they
   refuse a signed pointer older than their floor, a rollback). Commit.
4. Tag and push: `git tag vX.Y.Z && git push origin vX.Y.Z`.

Once the signed pointer moves, every hub on an earlier release installs the new one by
itself and then updates its machines (docs/design/self-update.md). A broken release is
rolled back on each hub that cannot start it, but publish the fix as a new version. The
update protocol (`worker.update`) is frozen: change it only by adding optional fields.

The workflow builds with GoReleaser (the GitHub release, the packages, the container), then
publishes to syre.dev the way smaq does, with `tools/release/`:

| Step | What |
|---|---|
| `stage.sh dist <out>` | `<out>/<version>/`: the combined `syre_<version>_<os>_<arch>` archives and `SHA256SUMS` |
| `publish.sh sign <out> <key.pem>` | `SHA256SUMS.sig`, with JumpKick's release key (refuses any other) |
| `publish.sh upload <out>` | `gs://jumpkick/syre/releases/<version>/` |
| `publish.sh pointer <out> <key.pem>` | once the site serves every file as signed: the signed `latest/LATEST` (the release is live) |
| `publish.sh verify <out>` | the pointer and sums as `https://syre.dev/releases` serves them |
| `publish.sh hosting` | `firebase deploy` of `hosting/public` (site `syre`, project `jkbuild`) |
| `publish.sh github <out>` | `SHA256SUMS` and its signature onto the GitHub release |
| `publish.sh install-check` | `curl <site>/install.sh \| sh` from a clean home installs this version |

It needs the repository secrets `SYRE_RELEASE_RSA_KEY_PEM` (the release key) and
`SYRE_RELEASE_GCS_SA_JSON` (a service account that writes `gs://jumpkick/syre/` and deploys
the Hosting site). The same steps run by hand from the machine that holds the key; prefix
them with `SYRE_SITE=https://syre.web.app` until syre.dev's DNS is live. Run the workflow by
hand (no tag), or set `SYRE_RELEASE_DRY_RUN=1` (and `SYRE_RELEASE_DRY_RUN_KEY` to a throwaway
key) locally, for a dry run that prints every `gsutil`, `firebase` and `gh` command instead.
Homebrew, winget and the AUR stay parked (`.goreleaser.yaml`).

## License

Apache License 2.0 — see [LICENSE](./LICENSE).
