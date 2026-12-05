# Guest machines (host-proxied syred)

Status: proposed design (2026-12-03).

## Problem

Syre’s primary machine transport is SSH (`TransportSSH` in `internal/controller/transport.go`):
the hub connects to `sshd` on port 22 with its own key, and a forced command (`syred attach`)
bridges stdin/stdout to `syred`’s local socket.

On Windows, OpenSSH Server takes port 22. WSL guests on that host cannot bind port 22 without
manual port remapping, `sshd` setup, and firewall rules—breaking turn-key onboarding for one of
the most common developer setups (Windows host + WSL Linux guest). The same friction applies to
macOS Linux VMs/containers (Apple `container`, Lima/Colima, OrbStack, Podman Machine) and
long-lived Docker/Podman dev containers.

Users should be able to add a WSL distro, macOS container/VM, or dev container with one click,
without installing `sshd` inside the guest, opening ports, or configuring guest-to-host
networking.

## Decisions

- **Proxy over host → guest `exec` stdio, not a host HTTP proxy for outbound WebSocket.**
  Every guest runtime provides a native host → guest `exec` stdio channel (`wsl.exe`,
  `docker exec -i`, `podman exec -i`, `container exec -i`, `limactl shell`, `orb`). Reusing
  `syred attach` over that stdio stream keeps the guest in standard `runLocal` mode:
  - works with `TransportSSH` (where the hub’s HTTP port is never reachable from the host);
  - needs no guest `sshd`, no guest-to-host TCP, no Windows Defender Firewall rules (which
    block WSL2 NAT → Windows TCP by default), and works even in `--network=none` containers;
  - needs no outbound machine credentials or join codes (SSH/host trust carries through).
- **Hub pushes binaries; `syred` does not vendor cross-platform binaries.**
  Embedding Linux `amd64`/`arm64` binaries inside Windows/macOS `syred` would add ~20–35 MB per
  binary and slow down every bootstrap and self-update. The hub already downloads, verifies, and
  caches signed release archives for every `(OS, Arch)` (`internal/sshutil/daemon_pkg.go`,
  `internal/controller/update.go`) and streams them in chunks over the worker link.
- **One SSH attach session per guest on SSH hosts (no WS-in-WS multiplexing in v1).**
  Reuses `attacher`, `CommandConn`, `restartTracker`, per-worker PTY drop queues, and
  `authorized_keys` `--allow=<id1>,<id2>` (`internal/hubkey/hubkey.go`) unchanged, and keeps
  host `syred` out of the data plane so host restarts/updates do not drop guest sessions.
  Multiplexing over an outbound host’s WebSocket is deferred to Phase 3 if needed.
- **Three-tier cheap discovery.**
  - **Tier 0 (zero-cost, always visible):** Windows local hub and Windows `syred` read the
    user’s default WSL distro directly from the Windows Registry (`HKCU\...\Lxss`, < 1 ms, no
    subprocess, does not wake WSL). The local default WSL distro is always offered in the Add
    Machine dialog—even on first run before the Windows host itself is added.
  - **Tier 1 (capability advertisement):** `MachineFacts` advertises installed guest runtimes
    (`guest_runtimes`) using cheap `LookPath` / socket-stat checks only.
  - **Tier 2 (on-demand enumeration):** Opening the Add Machine dialog fans out a `guest.list`
    RPC only to connected hosts with non-empty `guest_runtimes`, with short timeouts and caching.
- **Shared hardware accounting.**
  Guest worker rows inherit their parent host’s `HostGroup` and record `parent_worker_id` so
  scheduling and capacity tracking know they share CPU, RAM, and GPU.

## Architecture

### Data plane

Today’s SSH attach path:

```
Hub ──(ssh: syred attach <host-id>)──▶ Host syred attach ──(UDS)──▶ Host syred (runLocal)
```

Guest attach path (remote SSH host):

```
Hub ──(ssh: syred attach <guest-id>)──▶ Host syred attach
                                            │
                                  (wsl.exe / docker exec -i)
                                            ▼
                                        Guest syred attach ──(UDS)──▶ Guest syred (runLocal)
```

Guest attach path (local Windows/macOS hub):

```
Hub ──(direct exec: wsl.exe / docker exec -i)──▶ Guest syred attach ──(UDS)──▶ Guest syred (runLocal)
```

The hub still runs `websocket.Dial("ws://syred/attach")` over the resulting `net.Conn`
(`sshutil.CommandConn`), so `ServeWorkerConn`, compression (`linkCompression`), hello/resync,
spooling, and self-update work identically to native machines.

### Host guest registry (`guests.json`)

Each host `syred` maintains `<stateDir>/guests.json` (mode `0600`, atomic temp-file rename):

```json
{
  "guests": {
    "0195c8a2-....": {
      "kind": "wsl",
      "target": "Ubuntu-24.04",
      "user": "",
      "exe": "/home/bryan/.local/bin/syred",
      "name": "bryan-pc-ubuntu",
      "added_at": "2026-12-03T22:00:00Z"
    }
  }
}
```

When `syred attach <id>` runs on a host:
1. Validate `<id>` against `--allow` (existing `worker.AttachRequest`).
2. Check if the daemon's local socket (`worker.LocalSocketPath(stateDir, id)`, in the user's
   runtime directory) exists; if so, bridge stdin/stdout to the local socket
   (existing behavior).
3. Otherwise look up `<id>` in `<stateDir>/guests.json`. If found, invoke the matching driver’s
   `ExecAttach(ctx, entry, os.Stdin, os.Stdout, os.Stderr)`.
4. If neither exists, exit with `DaemonDownMarker` (`syred is not running here ...`) so the
   hub’s `ClassifyAttachFailure` and `restartTracker` behave normally.

Because `internal/hubkey` already supports comma-separated worker IDs on one `authorized_keys`
line (`command="syred attach --allow=<host-id>,<guest-id1>,<guest-id2>"`), adding or removing
a guest only updates that `--allow` list—no new SSH keys or personal-key SSH sessions are needed
after the host is bootstrapped.

## Guest driver interface (`internal/guest`)

Shared between `syred` (for remote hosts) and `syre` (so a local hub can manage local WSL /
container guests even if the host itself is not registered as a worker):

```go
type Kind string

const (
    KindWSL            Kind = "wsl"
    KindDocker         Kind = "docker"
    KindPodman         Kind = "podman"
    KindAppleContainer Kind = "apple-container"
    KindLima           Kind = "lima"
    KindOrbStack       Kind = "orbstack"
    KindPodmanMachine  Kind = "podman-machine"
)

type DiscoveredGuest struct {
    Kind      Kind   `json:"kind"`
    Target    string `json:"target"`               // distro name, container ID/name, VM name
    Label     string `json:"label"`                // human-friendly display name
    OS        string `json:"os"`                   // "linux"
    Arch      string `json:"arch,omitempty"`       // "amd64" | "arm64" (if known without waking)
    State     string `json:"state"`                // "running" | "stopped" | "unknown"
    IsDefault bool   `json:"is_default,omitzero"`  // e.g. default WSL distro
    WorkerID  string `json:"worker_id,omitempty"`  // set if already registered in guests.json
}

type Driver interface {
    Kind() Kind
    // Available is a cheap, non-waking check (LookPath, registry key, or socket stat).
    Available(ctx context.Context) bool
    // List enumerates guests without starting stopped VMs/daemons.
    List(ctx context.Context) ([]DiscoveredGuest, error)
    // ProbeArch returns the guest's GOOS/GOARCH (may start a stopped guest at bootstrap time).
    ProbeArch(ctx context.Context, target, user string) (goos, goarch string, err error)
    // InstallBinary streams the syred binary into the guest and returns its guest path.
    InstallBinary(ctx context.Context, target, user string, bin io.Reader) (exe string, err error)
    // RunCommand executes a short command inside the guest (syred id, install-hooks, install).
    RunCommand(ctx context.Context, target, user string, argv []string, stdin []byte) (stdout string, err error)
    // ExecAttach bridges stdio to `<exe> attach <workerID>` inside the guest.
    ExecAttach(ctx context.Context, entry Entry, in io.Reader, out, errOut io.Writer) error
}
```

### Runtime command matrix

| Kind | Cheap `Available` | Non-waking `List` | `ExecAttach` |
|---|---|---|---|
| `wsl` | `HKCU\Software\Microsoft\Windows\CurrentVersion\Lxss` exists | Registry subkeys (`DistributionName`, `DefaultDistribution`), excluding `docker-desktop*`; optional `wsl.exe -l --running` if WSL service is already up | `wsl.exe -d <target> -- <exe> attach <id>` |
| `docker` | `LookPath("docker")` + daemon socket reachable | `docker ps -a --format json` (2 s timeout) | `docker exec -i <target> <exe> attach <id>` |
| `podman` | `LookPath("podman")` | `podman ps -a --format json` (2 s timeout) | `podman exec -i <target> <exe> attach <id>` |
| `apple-container` | `LookPath("container")` (macOS) | `container ls --all --format json` | `container exec -i <target> <exe> attach <id>` |
| `lima` | `LookPath("limactl")` + `~/.lima` exists | `limactl list --json` (reads metadata, no VM start) | `limactl shell <target> -- <exe> attach <id>` |
| `orbstack` | `LookPath("orb")` (macOS) | `orb list -f json` | `orb -m <target> <exe> attach <id>` |
| `podman-machine` | `LookPath("podman")` (macOS/Windows) | `podman machine list --format json` | `podman machine ssh <target> <exe> attach <id>` |

## Discovery (cheap & progressive)

Discovery is split into three tiers so the Add Machine dialog opens instantly, never wakes idle
VMs or daemons, and scales cleanly across fleets.

### Tier 0 — Always-visible default WSL (zero subprocesses)

On Windows, reading `HKCU\Software\Microsoft\Windows\CurrentVersion\Lxss` via
`golang.org/x/sys/windows/registry` takes < 1 ms, spawns no process, and never starts the WSL
service or any distro:
- `DefaultDistribution` gives the GUID of the user’s default distro.
- Subkey `<GUID>\DistributionName` gives its name (e.g. `Ubuntu-24.04`).
- Internal Docker Desktop distros (`docker-desktop`, `docker-desktop-data`) are filtered out.

Where Tier 0 surfaces:
1. **Local Windows hub (`GET /api/setup`):** `detectLocal()` includes `local_wsl_default`
   (distro name, whether already added, worker ID if registered). The Add Machine dialog always
   shows the user’s local default WSL distro alongside "This machine", even on first run before
   Windows itself is added.
2. **Remote Windows hosts (`worker.hello` → `MachineFacts`):** `collectPlatformFacts` includes
   `default_wsl_distro` in `MachineFacts` so the hub knows about it as soon as the Windows host
   connects.

### Tier 1 — Runtime capability advertisement

During normal `MachineFacts` collection (cached, low frequency), every `syred` populates:
- `guest_runtimes`: slice of `guest.Kind` values where `Driver.Available()` is true.
- `default_wsl_distro`: Windows only, from Tier 0.

No guest enumeration happens on startup or heartbeats.

### Tier 2 — On-demand enumeration when Add Machine opens

When the browser opens the Add Machine dialog (or clicks Refresh):
1. The dialog renders immediately with Tier 0 items ("This machine", local default WSL, remote
   hosts’ default WSL, and `~/.ssh/config` hosts).
2. In parallel, the browser requests `GET /api/guests/discover` (optional `?host=<worker_id>`
   and `?refresh=1`).
3. The hub fans out `guest.list` RPCs only to connected hosts whose `guest_runtimes` is
   non-empty (plus local drivers if the hub runs locally without a local `syred`).
   - Per-host timeout: 3 seconds.
   - Hub-side cache: 30 seconds per host (bypassed with `?refresh=1`).
   - Results can stream progressively (SSE or per-host responses) so one slow host never blocks
     the dialog.

### Keeping the Add Machine UI uncluttered

Developers often run 15–30 `docker compose` containers alongside one or two real dev
environments. The UI groups discovered guests into two buckets:
- **VMs & Distros (shown inline):** WSL distros (default badged first), Lima, OrbStack, Podman
  Machine, Apple `container` Linux machines.
- **Containers (collapsed / searchable section per host):** Docker and Podman containers,
  preferring running containers and highlighting devcontainers (e.g. `devcontainer.*` labels)
  if present.

Already-added guests are matched by `(parent_worker_id, kind, target)` or `worker_id` and shown
as "Added" (just like `workerMatchesHost` does for `~/.ssh/config` today).

## Bootstrap, lifecycle, and updates

### Protocol messages (hub ↔ host `syred`)

New JSON control messages in `internal/protocol`:
- `guest.list` / `guest.list.result`: enumerate guests on this host.
- `guest.bootstrap` / `guest.bootstrap.stage` / `guest.bootstrap.result`: install `syred` into a
  guest, start it, record `guests.json`, and update `authorized_keys` (`--allow`).
- `guest.binary.req` / `guest.binary.chunk`: host pulls the guest’s `syred` release archive from
  the hub in 1 MiB chunks (reusing the exact chunking and Ed25519 `SHA256SUMS` verification
  pattern from `internal/worker/daemon_update.go`).
- `guest.start` / `guest.stop` / `guest.remove`: lifecycle RPCs invoked by `restartTracker` or
  machine removal.

### Bootstrap pipeline

When the user clicks **Add** on a guest (local or on a connected SSH host):
1. **Probe guest:** Run `uname -s && uname -m` inside the guest via the driver (for WSL, this
   also wakes the distro cleanly).
2. **Acquire binary on hub:** Hub resolves `syred` for `(linux, <arch>)` via existing
   `acquireDaemonBinary` / `<DataDir>/updates/<version>/` (dev build or signed release archive).
3. **Stream & verify:** Hub streams the signed archive (or dev binary) to the host `syred`,
   which verifies `SHA256SUMS` with its built-in release key and extracts `syred`.
4. **Inject binary into guest via stdin:** No `scp`, `tar`, or bind mounts required:
   ```sh
   umask 077 && mkdir -p "$HOME/.local/bin" && \
     cat > "$HOME/.local/bin/syred.tmp" && \
     chmod 755 "$HOME/.local/bin/syred.tmp" && \
     mv -f "$HOME/.local/bin/syred.tmp" "$HOME/.local/bin/syred"
   ```
5. **Identity & hooks:** Host runs `<exe> id` (learning `<guest-id>`) and `<exe> install-hooks`
   inside the guest.
6. **Start guest daemon:** Host runs `<exe> install --name <name> --host-group <host-group>`
   inside the guest (systemd user unit when systemd is running, else `nohup` fallback, matching
   `internal/sshutil/bootstrap.go`).
7. **Register proxy:** Host writes `<guest-id>` to `~/.syre/guests.json` and, if this host is
   SSH-attached, adds `<guest-id>` to the hub’s `authorized_keys` `--allow` list via
   `internal/hubkey`.
8. **Attach:** Hub persists the guest worker row and starts its attach loop.

### Restart, self-update, and removal

- **Auto-restart:** When `restartTracker` (`internal/controller/restart.go`) sees
  `AttachDaemonDown` for a guest whose parent host is online, it sends `guest.start` to the
  parent host (or runs the local driver directly if local)—never needing the user’s personal
  SSH key again.
- **Self-update:** Because a guest `syred` connects to the hub like any other worker, mandatory
  self-update (`internal/controller/update.go`) updates it automatically over its own link. For
  containers where `syred` was injected into a writable path (`$HOME/.local/bin/syred`),
  `updateUnsupported()` should allow self-update when the binary path is writable rather than
  blanket-refusing whenever `/.dockerenv` or `/run/.containerenv` exists.
- **Removal:** Removing a guest from the hub sends close code `WSCloseWorkerRemoved` to the
  guest (which stops and uninstalls itself) and sends `guest.remove` to the parent host (which
  deletes the `guests.json` entry and removes `<guest-id>` from `authorized_keys --allow`).
- **Direct file transfers:** Guests without `sshd` automatically fall back to the hub relay
  (`docs/design/transfer-channel.md`). Optionally, `syred receive` on the host can later proxy
  to guests the same way `syred attach` does.

## Data model & hub changes

In `internal/store/store.go`:
- Add launch mode `LaunchGuest = "guest"`.
- Add fields to `store.Worker`:
  - `ParentWorkerID string` (empty when the guest is hosted directly by the local hub without a
    registered host worker).
  - `GuestKind string` (`"wsl"`, `"docker"`, …).
  - `GuestTarget string` (distro/container/VM identifier).
- Set `HostGroup` to the parent host’s `HostGroup` (or local hostname when `ParentWorkerID == ""`).

In `internal/controller/transport.go`:
- `transportFor(store.LaunchGuest)` maps to:
  - `TransportSSH` (using the parent worker’s `SSHTarget` and the guest’s `w.ID`) when
    `ParentWorkerID` refers to an SSH host;
  - `TransportLocal` (dialing via local `guest.Driver.ExecAttach`) when the guest is local to
    the hub.

## WSL-specific details & edge cases

1. **UTF-8 output:** Always set `WSL_UTF8=1` in the environment of `wsl.exe` invocations;
   without it `wsl.exe` emits UTF-16LE.
2. **Stdout hygiene on cold start:** `ExecAttach` must keep stdout strictly binary-clean for the
   HTTP/WebSocket handshake and capture `wsl.exe` stderr into a `tailBuffer` (like
   `sshutil.CommandConn`) for error classification and diagnostics.
3. **WSL idle auto-shutdown:** WSL2 shuts down a distro ~8 seconds after the last foreground
   interop process exits. While the hub is attached, the long-lived
   `wsl.exe -d <distro> -- syred attach <id>` process keeps the distro alive. When the hub
   disconnects (e.g. laptop sleep), distros with `systemd=true` (default on modern WSL2) keep
   background services alive longer; non-systemd distros will exit cleanly and be restarted on
   reconnect via `guest.start`.
4. **Per-user distros under Windows OpenSSH:** WSL distros belong to the Windows user account.
   Because Syre’s hub SSH key is installed into that same user’s `authorized_keys`, `sshd` runs
   `syred attach` as that user and sees their WSL distros.
5. **Identity isolation:** WSL has its own `/etc/machine-id` and Linux `$HOME`, distinct from
   Windows `MachineGuid` and `%USERPROFILE%`. Containers that bind-mount host `$HOME` are
   already isolated by `internal/worker/identity.go` (`worker-id-<name>-<isolation>`) and
   the local socket's key, a hash of the state directory and the worker id.

## Rollout phases

1. **Phase 1 — WSL on `local` and `ssh` hosts:**
   - `internal/guest` package with `Driver` interface and `wsl` driver (including Registry Tier 0
     discovery).
   - Host `guests.json` + `syred attach` guest fallback.
   - Hub `LaunchGuest` storage/transport + `guest.list` / `guest.bootstrap` / `guest.start` /
     `guest.remove` RPCs + binary streaming.
   - Add Machine dialog: always show local default WSL + remote hosts’ default WSL + on-demand
     additional WSL distros.
2. **Phase 2 — macOS & Linux guest drivers:**
   - `docker`, `podman`, `apple-container`, `lima`, `orbstack`, `podman-machine` drivers behind
     the same `guest.Driver` interface.
   - Collapsible/searchable Containers section in Add Machine dialog.
3. **Phase 3 (only if needed) — Outbound host tunneling:**
   - Multiplex guest attach streams over an `outbound` host’s WebSocket if NAT-ed hosts needing
     guest support becomes a real requirement.
