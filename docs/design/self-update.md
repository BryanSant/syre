# Self-update (SYR-6CE34)

Syre updates itself: the hub finds a release on syre.dev, installs it, and then brings
every machine's syred to the same version. Updates are **mandatory**. A person can only
choose *when* (Update now, or let busy machines finish first, until a deadline).

## Decisions

- **No drain and no overlapping daemons.** An update restarts the hub and each syred.
  Running two syred generations at once (active and draining connections, a supervisor, a
  mixed-version window) was rejected: at several releases a week its complexity would run
  on every update. Where losing work at a restart matters, the answer is a process per
  session that outlives syred (SYR-JYCS4), not a drain. Fleet commands have one
  (`fleet-exec.md`, "Commands outlive syred"); agent sessions and terminal tasks do not yet.
- **The hub updates at once.** A hub restart interrupts nothing: agent sessions live in
  syred, the spool covers the link, browsers reconnect. The quiet window is for syreds.
- **Agents are not warned ahead.** Their state is already on disk, and a warning costs
  tokens and invites rash actions. People see a countdown banner. Agents get a factual note
  *after* the restart.
- **No compatibility promise for the update messages.** `worker.update`, its status
  message (`internal/protocol/update.go`) and the stream that carries the archive change
  like the rest of the protocol. A
  syred that cannot take the current hub's update is reinstalled. A syred updates from
  the syred-only archive and refuses the combined one.
- **Interrupted chats continue on their own by default** (a setting).
- On Windows and Linux, **Check for Updates…** is in the tray; on macOS also in the Syre
  menu.

## Releases and trust

`internal/release` reads releases exactly as `hosting/public/install.sh` does:

- `<base>/latest/LATEST` is three lines (`version`, `issued`, `signature`), the signature
  RSA-3072 PKCS#1 v1.5 SHA-256 over the first two lines, with JumpKick's release key
  (`release.ReleaseKeySPKI`, the installers' key);
- `<base>/<version>/SHA256SUMS` and `SHA256SUMS.sig`; per platform,
  `syre_<version>_<os>_<arch>.tar.gz` (`.zip` on Windows) holds syre and syred (the hub
  installs and updates from it) and `syred_<version>_<os>_<arch>.tar.gz` holds syred alone
  (a syred updates from it);
- base `https://syre.dev/releases`, falling back to `https://syre.web.app/releases`;
  `SYRE_DOWNLOAD_URL` / `SYRE_SITE` override (https, loopback http, `file:///`).

The hub rejects a pointer older than one it saw before (`update.issued`), and a pointer
naming a version not newer than its own is "up to date". Development builds (`dev`,
`git describe` past a tag, snapshots) never update; `SYRE_UPDATE_ANY_BUILD=1` lets one do
so for testing.

A syred never trusts the hub for the archive: `worker.update` carries the signed
`SHA256SUMS`, and syred checks the signature with its own built-in key before it trusts the
archive's hash.

## The hub

`internal/fleetupdate`:

1. **Check** at startup (after 30 s) and every 6 h, or when the Update dialog opens
   (`POST /api/update/check`).
2. **Stage**: download and verify `SHA256SUMS`, the combined archive for the hub's platform
   and the syred archive for every machine's, into `<hub data>/updates/<version>/`. Only
   the staged and the running version are kept.
3. **Swap and restart**: extract the new `syre`, run `syre --version` to check it runs
   here and is that version, run the hidden `syre schema-checksum` to check it uses this
   hub's database schema, keep a copy of the running binary
   (`updates/previous/`), replace the binary in place (`atomicfile.ReplaceExecutable`,
   the same as `syre setup`: on Windows the running `.exe` is renamed aside to a name of
   its own, `<exe>.old-<id>`, and aside files nothing runs any more are removed by the
   next replace and when syre or syred starts), and restart (`internal/selfupdate`):
   - launchd (KeepAlive) and systemd (`Restart=always`): exit, and the service manager
     starts the new binary;
   - a Scheduled Task or a Windows service: a detached helper (`syre restart-after`)
     waits for the old process to exit and starts the service at once;
   - started by hand: exec in place (Unix), or the helper starts the new binary (Windows).
4. **Rollback watch**: the same helper waits up to 2 minutes for the new binary to write
   its version to `<home>/run/update-ok-hub` once it listens. If it doesn't, the helper
   copies the old binary back, restarts it, and records the rollback
   (`update-rolledback-hub`). The old hub then reports the failure, and does not apply that
   version again on its own (Update now does).
5. **After the restart** the new `syre serve` runs `syre setup --no-open --no-service`
   once (marker `update-setup-pending`), so Syre.app's launcher and the desktop entries
   match the new binary, as the installers do on every upgrade. This happens only when setup
   installed this hub.

A hub that a package manager installed updates through it when that needs no elevation
(`brew upgrade`, `mise upgrade`, `winget upgrade`). Otherwise (apt, dnf, pacman) the dialog
shows the command to run.

Syre never upgrades a database (AGENTS.md): a build creates its schema
(`internal/store/sqlite/schema/base.sql`, the only schema file) in a new
database and refuses any database whose recorded schema checksum differs. So a release
whose schema checksum differs from the running hub's is a clean break: the hub does not
install it (and with a package manager, does not restart on it), and the Update dialog
says to install that release, delete the Syre home (`~/.syre`, or the `--home` /
`$SYRE_HOME` directory) and re-run `syre setup`. The update takes no database backup and a
rollback restores only the binary.

## Machines

Once the hub runs the new version, every connected syred whose version differs (both
being release builds) is **closed to new work**:

- the scheduler, dispatch and provider placement skip it (`fleetupdate.Service.AcceptsNewWork`);
- prompts for its chats **wait in the hub** (`fleetupdate.Service.Hold`), and the chat shows a note.
  They are sent as soon as the machine is back on the new version.

Each such machine is updated **when it is idle** (no running turns, terminal tasks or
background jobs; a running fleet command does not count, since the update does not stop
it), or at the **deadline** (`update.deadline_minutes`, default 10, counted
from when the hub started on the new version, kept across hub restarts), or at once with
**Update now**. The hub sends `worker.update`, and syred (`internal/worker/daemon_update.go`)
then:

1. checks it can update itself. In a container, the image owns the binary (`unsupported`).
   A package manager updates through itself;
2. checks the signed `SHA256SUMS` and pulls its syred archive from the hub as one
   `worker.update` stream on its link's bulk socket (see "The bulk channel" in
   [transfer-channel.md](transfer-channel.md)), so every transport carries it and the
   machine needs no internet. The hub serves only an archive of the version it staged.
   The download has no deadline of its own: it fails when the hub sends nothing for 60 s
   or the link ends, and the bytes are hashed as they arrive and must match the signed
   hash and size. A failed download is not resumed; the update starts over when the hub
   next asks;
3. extracts `syred`, runs `syred --version`;
4. **stops cleanly**: reports what is busy (`worker.update.status` `stopping`, spooled,
   with each busy chat's last activity: the running tool call, background shells,
   sub-agents, and the terminal tasks), cancels each running turn with the agent's own
   interrupt, waits up to 10 s for it to end, closes every agent process, stops the
   terminal tasks. Fleet commands (`fleet_exec`) are left running: each has a host process
   of its own, and the syred that starts next adopts them (`fleet-exec.md`). Only a release
   that changes how commands are hosted ends them, as `canceled`;
5. swaps its binary (keeping the old one for the rollback watch), reports `restarting`, and
   restarts the same way as the hub.

When the machine reconnects on the new version:

- every chat the update interrupted gets a note built from that activity (for example:
  *"[Syre] Syre restarted box at 14:02 to update to 0.6.0. Your previous turn was
  interrupted during: Run: npm test. Background shells that were stopped: `npm run dev`.
  Sub-agents that did not finish: `refactor-auth`. Check the working tree and any partial
  results, then continue where you left off."*). With auto-resume on (the default) it is
  sent at once, so the chat continues. Otherwise it goes with the user's next message.
  Chats that were idle resume silently;
- terminal tasks the update stopped go back to the queue when their orphan policy says
  requeue. Otherwise they end with "Stopped by a Syre update; restart it to run it again.";
- the prompts that waited are sent.

A machine that does not come back within 4 minutes, comes back on the old version, or
reports a failure is marked failed and tried again after 15 minutes; its waiting prompts
are sent to the old version meanwhile. A machine whose rollback watch put the old syred
back (the new one did not start there) is not retried on its own: only Update now tries
that version again. Offline machines update when they reconnect.

## Surfaces

- **The Update dialog** (web, `features/update/`): opening it checks at once. It shows the
  versions, release notes, per-machine state and what an update would interrupt, plus
  Update now and the settings. It opens from the Syre menu on macOS, the tray, ⌘K,
  Settings → Updates, and `/updates` (`syre open --path /updates`).
- **The update banner** while the hub restarts or machines are closed, with the countdown.
- REST: `GET /api/update`, `POST /api/update/check`, `POST /api/update/apply`,
  `PUT /api/update/settings`. Pushed to browsers as `update.status`.
