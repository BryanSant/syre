# Fleet transfer channel (design)

Status: agreed 2026-11-28 (SYR-5H78D, under SYR-PT1ZS). Keys, peer lines and grants are
built (SYR-DRQAZ: `internal/transferkey`, `internal/hubkey/peer.go`,
`internal/transfer/broker`); the encoding is built (SYR-H41JX:
`internal/transfer/encoding`); execution is built (SYR-M32P9: `syred receive`, the probe,
path selection, the relay and audit; see Execution).

Since D4, the channel carries **only files that are not git's business** (a compiled
binary, screenshots, logs: the `files` kind, SYR-ZDB03). Git state (a migration's, a
machine switch's, an epic's integration branch) moves through the hub's shadow repos
instead ([snapshots.md](snapshots.md), "Captures" and "Restores"): every turn already
reaches the hub, so the hub serves the state even when the machine that made it is
offline, and one incremental bundle over each machine's link replaces a bundle, a
tarball and a deleted-files list per repo. The bundle and working-tree kinds and the
shared-remote path are deleted.

## Problem

Moving files between machines went through the hub. When the hub is a laptop on hotel Wi-Fi that hop is slow or
impossible. Control stays hub-and-spoke; bulk data should be able to go **directly between
two daemons**, arranged by the hub, with keys Syre manages, and through the hub when the
two can't reach each other.

## Decision

**Use the system sshd with a forced command, the way the hub already reaches machines**
(`internal/hubkey`): each daemon has its own SSH key; a receiving machine's
authorized_keys holds one line per peer daemon, restricted to
`syred receive --from=<peer worker id>`; every transfer is authorized by a **one-time grant
signed by the hub**. Machines whose sshd can't be reached (no Remote Login on macOS, no
OpenSSH Server on Windows, outbound-only joins) **fall back to the hub relay**.

A built-in `x/crypto/ssh` endpoint is not built now. It stays the option if relays turn out
to be common in practice (it would work without sshd, at the cost of a listening port and
our own SSH server code).

### Options compared

| | System sshd + forced command | Built-in Go SSH endpoint (on demand) |
|---|---|---|
| Needs on the receiver | sshd running (Linux usually; macOS Remote Login off by default; Windows OpenSSH Server optional) | nothing |
| Network | port 22 as today | a new listening port, opened per transfer (firewalls, NAT) |
| Code we own on the attack surface | the forced command (`syred receive`), small | an SSH server, auth, channel handling |
| Already proven in Syre | yes: the hub's attach key (`hubkey`, `sshutil.AttachArgs`) | no |
| Key placement | authorized_keys line per peer (like the hub's) | in-process allow list |
| Works for machines joined by code | only if sshd is reachable | yes, if the port is reachable |

The forced-command route reuses hardened, audited infrastructure and adds no listener;
the machines that most need direct transfer (Linux boxes, servers added over SSH) already
run sshd. The relay covers the rest.

## Keys

- **Daemon keys.** Each syred makes an ed25519 key pair at install (or on first need) in
  its state dir. The private key never leaves the machine. The public key goes to the hub
  in `worker.hello` (fact `transfer_pubkey`).
- **Peer lines.** When the hub first arranges a transfer from A to B, it asks B's syred to
  add A's line, in the same managed block as the hub's:
  `command="<syred> receive --from=<A id>",no-pty,no-agent-forwarding,no-port-forwarding,no-X11-forwarding ssh-ed25519 … syre-peer:<A id>@<hub id>`.
  Removing A from the fleet removes its lines everywhere (and B's syred drops lines for
  peers the hub no longer lists, on hello).
- **Hub signing key.** The hub signs grants with its own ed25519 key; daemons pin the hub's
  public key at join (they already pin the hub's identity) and verify every grant. A
  state dir keeps the keys (`transfer-hub-<hub id>.pub`) of exactly the hubs an identity in
  it is linked to (the hub its outbound spool is bound to): linking to a hub (`syred
  hub-key add`, every connect) removes the keys of hubs nothing there is linked to any
  more, such as a hub recreated with a new id, and `syred uninstall` removes them with the
  last identity.

## A transfer

1. The hub decides a direct transfer (A to B), records it, and issues a **grant**:
   `{transfer_id, from, to, kind (files), encoding (none | zstd), dest (a
   staging name, not a path), max_bytes, not_after (≤ 10 min), hub signature}`.
2. B is told to expect it (`transfer.expect` with the grant); A gets the grant and B's
   address (its SSH target, or Tailscale/LAN address from facts).
3. **Probe and send.** A runs ssh (the same hardened options as the hub's attach:
   `IdentitiesOnly`, no agent, no forwarding, pinned host keys) with its daemon key to B.
   The forced command `syred receive --from=A` reads the grant from stdin first, checks the
   signature, `from`, `to`, expiry and that the transfer id is unused, then decodes the rest
   of stdin with the grant's `encoding` and streams at most `max_bytes` decoded bytes into
   B's staging dir under its state dir (see Encoding). Anything else is refused.
4. If the connection fails within a few seconds, or the grant is refused, A **relays through
   the hub** (the bytes ride the machines' bulk sockets, chunked, with the same transfer
   id; see "The bulk channel").
5. Both ends report the result; the hub audits issuance, path (direct / relay), size, time
   and outcome. B moves the staged data into place only when the hub says the transfer
   completed and only into the destination B itself owns (a checkout it provisions).

## Encoding

Decided 2026-11-28 (SYR-H41JX). Built as `internal/transfer/encoding`; SYR-M32P9 uses it
on both paths.

- **What is compressed.** Files tarballs stream through zstd (`encoding: zstd`,
  `github.com/klauspost/compress/zstd`, pure Go) at level 3. The hub sets the encoding from
  the kind, and issues `none` when the sender's prepare reports the tarball
  incompressible: at least 90% of its file bytes are in files that are compressed
  already. A file counts as compressed by its extension, by its header's magic bytes, or
  when zstd level 1 keeps 92% or more of its first 64 KiB
  (`internal/transfer/encoding/detect.go`). The same test picks the encoding of a blob
  upload or download and of a stream, per transfer, with two more rules: payloads under
  512 bytes are sent raw, and so is everything on a local link (the unix socket), where
  compression only costs CPU.
- **Where.** In syred, at the application level, not with ssh `-C`: the same encoded bytes
  go over ssh on the direct path and as relay chunks on the hub path, so both get it and
  the hub relays without decoding.
- **Framing.** The encoding is a signed grant field (`encoding`, always present), not a
  per-stream or per-chunk header. On the direct path stdin is the grant, then the encoded
  stream to EOF. On the relay, chunks carry the transfer id, a sequence number and encoded
  bytes; the receiver feeds them in order to the same decoder. The receiver decodes with
  the grant's encoding only, so a sender can't pick another one: changing it breaks the
  signature.
- **The byte cap is on decoded bytes.** `max_bytes` is what B may stage, which is what the
  disk-filling threat is about. The receiver also caps what it reads off the wire at
  `max_bytes` for none and `max_bytes + max_bytes/256 + 64 KiB` for zstd (zstd's worst
  case on incompressible data), so a sender can't stream unbounded bytes that decode to
  nothing (skippable frames). B's free-space check uses `max_bytes`.
- **Decompression bombs.** The decoder stops at `max_bytes` decoded bytes, whatever the
  ratio, and fails the transfer (`ErrTooLarge`); nothing is moved into place. Frames that
  ask for a window over 8 MiB are refused before the decoder allocates it (the encoder uses
  8 MiB), and the decoder runs single-threaded in low-memory mode, so a receiver holds
  about one window per transfer. A stream that does not decode, a truncated one and a bad
  checksum fail with `ErrCorrupt`; transport errors come back as they are.
- **Measured.** A tar of this repo without `.git`, `node_modules` and build output (10 MiB,
  `BenchmarkWorkingTreeTarball`, Apple M4): level 1 (= 2 in klauspost) 3.8x at 435 MB/s on one
  core (536 MB/s on ten), level 3 4.2x at 400 MB/s (483 MB/s on ten); decoding about
  1.9-2.0 GB/s. Both are far faster than any WAN, so level 3's smaller stream wins.
- **Relay and double compression.** The control link compresses with permessage-deflate
  on ssh and outbound links (SYR-SFYXV) and `coder/websocket` has no per-message switch,
  so relayed chunks, like all bulk bytes, travel on a separate websocket with compression
  off: the bulk channel, below.

## The bulk channel

Every machine's link to the hub is two WebSockets. The **control link** carries JSON
(hello, heartbeats, RPCs, the spool, chat events) and terminal frames, with
permessage-deflate on ssh and outbound links. The **bulk socket** carries bulk bytes only,
with compression off. It exists so that megabytes of file data never run through the
control link's deflate (zstd output gains nothing from it and pollutes its dictionary) and
never sit in front of a heartbeat, an RPC answer or a keystroke.

**What travels on it.** Four frame types, and nothing else: relay chunks (`0x10`), blob
upload chunks (`0x11`), blob download data (`0x12`) and stream data (`0x13`).
`protocol.IsBulkFrame` is the test. A bulk frame sent on the control link is dropped by
its reader, and any other frame sent on the bulk socket is dropped by its reader, on both
the hub and syred. Every control message of these transfers (open, ready, ack, close,
done, abort) stays on the control link.

**Opening it.** The bulk socket is opened on demand by the first bulk frame to send and
belongs to one control link:

- When the hub accepts `worker.hello` it mints a 32-byte random token for that link and
  sends it in `bulk.ready`. The token is the bulk socket's credential.
- The side that dialed the control link dials the bulk socket. An outbound syred dials
  `<hub>/ws/worker/bulk` with its machine credential, `X-Syre-Worker` and
  `X-Syre-Link-Token`; the hub accepts it only when the credential is valid, is not a
  removed machine's, names the same machine as the header, and the token is that
  machine's live link's. For ssh, local and guest machines the hub dials syred's local
  socket at `/syred/bulk` over a second connection of the same transport (a second `ssh`
  process for ssh), with the hub id and the token; syred accepts it only for its current
  link's token and never while another hub is attached. That connection (the `ssh`
  process) lives as long as the socket: only its handshake is bounded by the dial's 15 s.
- The side that does not dial asks with `bulk.dial` on the control link. A dial that does
  not connect in 15 s fails the frame that wanted it.
- A browser `Origin` is refused, and the socket never negotiates permessage-deflate.

**Closing it.** A bulk socket with no frame in either direction for 60 s is closed by
whichever side notices first; the control link is untouched and the next bulk frame opens
a new one. An idle machine therefore holds one socket (and one `ssh` process), not two.
When the control link ends, its bulk socket ends with it and its token stops working; a
machine that reconnects gets a new token with its new link.

**Backpressure.** Each side queues at most 64 frames per bulk socket and a sender waits
for room, so a slow receiver slows its sender through TCP and through the transfer's own
ack window; nothing is dropped to make room and memory per socket is bounded (64 frames
of at most 256 KiB). The hub's bulk reader runs a frame's handler before it reads the
next, so one machine's bulk transfers share that machine's bulk socket in order, and none
of it is on the control link's reader.

**Order across the two sockets.** A control message and a bulk frame sent one after the
other can arrive in either order. Every protocol on the channel is written for that:
receivers are registered before the message that makes the peer send, the last frame of a
stream carries its own end marker, a blob sender waits for the ack of its last chunk
before it sends `blob.put.close` / `blob.get.done`, and a relay receiver that gets
`transfer.relay.close` early waits for the chunks it counts.

**When it drops.** Losing the bulk socket alone loses the frames in flight and nothing
else. Every transfer numbers its frames, so the receiver sees the gap on the next frame
(sent on a new socket) and fails the transfer, or sees nothing and fails it at its 60 s
stall timer; the owner of the transfer retries as it does for any failure (the blob
uploader and downloader on their own; a file download or an update when it is asked for
again). Nothing resumes mid-transfer. Closing for idleness loses nothing on the side that
closes: its decision and queueing a frame exclude each other, and a send that finds the
socket closing waits for it to be gone and goes on a new one. The one case left is a
frame already on the wire to a peer that decides to close in that instant (both sides
time the same 60 s); it is lost as any frame in flight is, and the transfer fails as
above.

### Streams

`internal/bulkstream` is one protocol for a one-shot binary stream between the hub and a
syred, used where a file moves once and there is nothing to retry or dedupe (blobs and
relays keep their own protocols). Either end holds an `Endpoint`.

| Kind | Opener | Direction | Carries |
|---|---|---|---|
| `fs.read` | hub | syred to hub (pull) | a file's original bytes, whole or one byte range: the file viewer, downloads (HTTP `Range`, 206), the editor's copy |
| `file.upload` | hub | hub to syred (push) | an attachment, written straight into the session's scratch folder |
| `worker.update` | syred | hub to syred (pull) | the staged release archive ([self-update.md](self-update.md)) |
| `guest.binary` | syred | hub to syred (pull) | the syred binary for a guest the host is bootstrapping |

- **Messages** (control link): `stream.open` (kind, a 36-character id, the target; on a
  push also the size and encoding), `stream.ready` (ok or an error and code; on a pull
  the size and encoding), `stream.ack`, `stream.done` (a push's result) and
  `stream.abort` (either end, any time).
- **Data** (bulk socket): `[0x13][flags][stream id: 36][seq: 8, big-endian][≤256 KiB]`,
  numbered from 1. The last frame has the EOF flag (`0x01`) and may be empty, so the end
  of the data is ordered with the data.
- **Flow control**: the receiver acks each frame once its consumer has taken it; the
  sender keeps at most 8 frames (2 MiB) unacked. A receiver buffers at most 16 frames, and
  a sender that overruns the window fails the stream.
- **Timeouts**: 30 s for `stream.ready`; 60 s without an ack (sender) or a frame
  (receiver) fails the stream; a push waits 60 s for `stream.done`.
- **Ending**: closing a pull's reader before EOF, a consumer's error, a cancelled context
  and a timeout send `stream.abort`, which stops the other end at once. When the control
  link ends, every stream on it fails on both sides (`Endpoint.PeerClosed`).
- **Encoding**: the sending side picks `none` or `zstd` per stream and names it in
  `stream.open` (push) or `stream.ready` (pull). See "What is compressed" under Encoding.
  The receiver caps decoded bytes at the size it asked for or was told.
- **Who may open what**: a kind is served only by the end that registered a handler for
  it. The hub serves `worker.update` and `guest.binary` and nothing else, so a machine
  cannot open `fs.read` or `file.upload` on the hub or reach another machine through it;
  syred serves `fs.read` (confined to `allowed_roots` as the file viewer is, and to the
  version the hub inspected) and `file.upload` (the name is sanitized and the file goes
  only into syred's scratch folder, at most 12 MiB). `worker.update` serves only an
  archive of the staged version by its base name; `guest.binary` only for a live
  bootstrap id, which the hub gave to that host alone.
- **Scope and limits**: a stream is keyed by the link it was opened on and its id, so
  another machine that reuses an id reaches nothing. One peer may hold 16 streams open on
  an endpoint; the next `stream.open` is refused.

## Threat model

| Threat | Mitigation |
|---|---|
| A compromised daemon pushes data to a peer on its own | B accepts only with a fresh hub grant naming A and B; the forced command does nothing else (no shell, no pty, no forwarding) |
| A stolen daemon key | Useful only with a valid grant, which only the hub issues; one-time ids; the key is revoked by removing the machine |
| Replay of a grant | Single use (B records transfer ids), short expiry |
| Path traversal / overwriting files | B writes only into its own staging dir under a name B derives; never a path from the sender |
| Disk filling | `max_bytes` (decoded) in the grant, B's free-space check before accepting |
| Decompression bomb | Decoder stops at `max_bytes` decoded; encoded bytes capped too; zstd window ≤ 8 MiB |
| A compromised hub | Can already run work on every machine; grants add no new power. Out of scope, as for the attach key |
| Eavesdropping | SSH encryption; relay rides the machine's bulk socket, over TLS or ssh as its control link is |
| A machine using another's bulk socket | The bulk socket needs the link's 32-byte token, sent only on that link, and (outbound) the same machine's credential; it ends with the link |
| Bulk data starving control traffic | Bulk frames are accepted on the bulk socket only; queues and windows are bounded |
| Host impersonation | Host keys pinned as for the hub's attach; first use takes them from the hub's record of each machine |

## Reachability

The hub picks direct when it has an address for B that A should reach: the SSH target it
installed B over, or a Tailscale/LAN address in B's facts on the same tailnet/subnet as A.
It does not probe ahead of time; the transfer's own connection is the probe, with a short
timeout and the relay as the fallback. Results feed placement later (prefer pairs that
connect directly).

As built (SYR-M32P9): every direct attempt's outcome goes into a per-pair cache (a pair
that connected is trusted for 10 minutes, one that did not is skipped for 2), so a pair
that just failed goes straight to the relay. `broker.Service.Probe` (and
`POST /api/transfers/probe`) runs an explicit probe for placement: A runs the same ssh
with a probe line instead of a grant, and B's `syred receive` answers once it has checked
that B's identity, the hub's grant key and A's peer line are there; nothing is spent or
staged. Machine facts carry no Tailscale/LAN address yet, so the address is the SSH target,
else the hostname B's daemon reported, else one the caller names (`MoveRequest.DirectTarget`).

## Execution (SYR-M32P9)

Built in `internal/transfer/broker` (hub), `internal/worker/transfer_exec.go`
and `transfer_receive.go` (daemon), `internal/transfer/payload` (sender data) and
`internal/transfer/stage` (receiver staging); the message flow is documented in
`internal/protocol/transfer_exec.go`. Choices made where the design was silent:

- **The API.** `broker.Service.Move(MoveRequest{From, To, Dir, Files})` moves a tarball of files
  under `Dir` on A to B and returns where it landed (B's staging dir). `POST
  /api/transfers` exposes it to operators and tooling.
- **Prepare first.** A writes the tarball into its outbox
  (`<state>/transfer-outbox/<move id>`) before the grant is signed, so the grant's
  `max_bytes` is the exact decoded size and B's free-space check is exact.
- **Paths, in order (updated SYR-RQQSE).** Syre never pushes temporary refs to a user's
  git remote. (1) *Direct* (skipped automatically for same-`HostGroup` host↔guest pairs such
  as Windows ↔ WSL, and for host-proxied guests with no `SSHTarget`) and (2) *relay* share
  one grant: A tries ssh, and relays when the connection fails before B accepted the grant
  (a refusal after acceptance, such as a stream over the cap, is final). A path can be
  skipped by the cache (above) or limited by the caller (`MoveRequest.Paths`).
- **Host keys.** The hub hands A the lines its own `known_hosts` has for B's address; A uses
  them on top of its own (`UserKnownHostsFile`), with `StrictHostKeyChecking=yes`.
- **`syred receive` framing.** stdin: one JSON line (the signed grant, or a probe), then the
  encoded stream to EOF; stdout: one JSON line (`accepted` or `refused`), then one with the
  receipt. It refuses unless sshd ran it as a forced command (`SSH_ORIGINAL_COMMAND` set),
  verifies against the hub key pinned in its state dir and the key on A's peer line, checks
  free space, then spends the grant.
- **Peer lines name a non-default state dir** (`--state-dir=<dir>`): sshd starts `syred
  receive` without the daemon's environment, so a daemon whose state dir is not `~/.syre`
  (`$SYRE_STATE_DIR`, a config) says where its hub key, ledger and staging dir are. Only
  paths needing no shell quoting are accepted.
- **Staging and commit.** B writes `<state>/transfer-staging/<dest>.partial` (never a path
  from the sender), verifies it, and records `<dest>.receipt.json` (encoded and decoded
  bytes, SHA-256 of the decoded data). The hub then sends `transfer.commit` with the SHA-256
  A computed at prepare time; B renames the data to `<state>/transfer-staging/<dest>` only if
  it matches, and discards it otherwise. Uncommitted staging is pruned after a day, the
  outbox after two hours.
- **Verification.** A tarball is read to the end and accepted only when every entry is a
  regular file, a directory or a symlink with a clean relative name that stays inside the
  tree.
- **Relay.** Chunks are binary frames `[0x10][transfer id][seq][≤256 KiB encoded bytes]`
  (128 KiB as sent). The hub forwards a chunk only on a relay it arranged, opened by the
  machine the grant names (it redeems the grant against that machine's registered key on
  open), and counts the bytes; it never decodes them. Flow control: at most 16 chunks in
  flight, B acks every 4, and a relay with no progress for 60 s fails. B feeds the chunks in
  order to the same decoder and staging as the direct path; a gap, a reorder or a close
  whose counts don't match fail it with `ErrCorrupt`. The chunks travel on the bulk
  sockets and the close on the control links, so a close that arrives before the last
  chunks is kept until they come.
- **Audit.** Each move is one `transfer.complete` or `transfer.failed` event: the actor,
  machines, kind, repo/dir and refs, encoding, path, encoded/decoded (and relayed) bytes,
  duration, outcome, the refusal, and every path attempted or skipped with its reason.
  Probes are audited as `transfer.probe`.

## Task migration (SYR-M7HZ5)

Built in `internal/sessionmove/migrate.go` (hub: `FleetService.MigrateTask`, `POST
/api/tasks/{id}/migrate`, `manage_work action=migrate`). It does not use this channel: a
task's repos move through the hub's shadow repos. A task moves from A to B in five steps:

1. **Stop** the session on A (a cancel with the request's grace period) unless it already
   ended. A's checkouts are never touched by a migration, whatever happens later.
2. **Capture** (`snapshot.Capture`): A snapshots each repo's checkout now (its commits and
   its uncommitted work, tracked changes, deletions and untracked files that are not
   ignored, as one snapshot commit above HEAD), bundles it without what the shadow repo
   has and puts the bundle into the hub's blob store over its link; the hub fetches it
   into the repo's shadow repo. **When A is offline**, an issue chat's work moves from the
   chat's latest turn the hub stored (`snapshot.Latest`); the result says so
   (`from_offline`), and names a newer turn the hub never received. A task whose machine
   is offline and has no chat (a PTY session) is refused. The files changed (committed
   since the base, uncommitted) are read in the shadow repo for the handoff note.
3. **Restore** on B (`snapshot.Place`, every repo or none): B gets each repo's bundle over
   its link, into its checkout of the repo (else a clone of the remote, else an empty
   repository), and makes Syre's checkout of it on the task's branch at exactly that HEAD
   with the uncommitted work uncommitted again, prepared from `.syre/checkout.toml`:
   `<workdir root>/.syre/checkouts/<dir>/<repo>` ([checkouts.md](checkouts.md)), where
   `<dir>` is the issue's sid for an issue chat or a multi-repo task, else
   `<task sid>-m<attempt>`. A checkout Syre made there before (an earlier run of the issue
   on B) is reused: what it had uncommitted is stashed (`syre: left in ... by an earlier
   run`), its branch moved (never over commits the moved work lacks). B's own branch of
   that name is never touched. The hub remembers the repository each checkout was cloned
   from for the chat's bindings until B reports a checkout of the repo.
4. **Start** on B: a new task pinned to B in that checkout (same agent, model, mode,
   origin, issue and work key; not A's account), with a handoff note as its prompt: the
   task, why it moved (and the failure category), the branch and head, the files changed
   and the ones too large to move, the last updates of the previous session and its
   summary. A migration starts a new session (`resume_note`); moving a chat with its
   agent's own session is a machine switch ([agent-chat.md](agent-chat.md#switching-machines)).
5. **Attempt**: a new attempt row, `cause = migration`, `prev_attempt_id` the task's
   latest attempt, `detail` where it came from. It is the new task's next number for an
   ad-hoc task (the lineage keeps counting: 1 on A, 2 on B) and the issue's next for a
   task on an issue; it stays open until the new task ends.

A failure at any step removes the checkouts made on B (`snapshot.Unplace`; a reused one
stays), records the attempt as failed (`failure_category = migration`, on the old task,
with the stage, `stop`, `capture`, `restore` or `start`, and the reason in `detail`), and
leaves the old task stopped, where the user can migrate it again or requeue it. Each
migration is one `task.migrate` or `task.migrate.failed` audit entry (repos, states,
attempt, files), an `action/migrate` fleet event on both tasks' timelines, and a
`migration` task event on each task.

A `failure_category` given for a task that is still running is stored on the attempt
the stop closes (failed with that category, not canceled), so a migration that then
succeeds teaches a learned placement rule (SYR-KX2YR) like one after a failed run.

### Issue chats and multi-repo tasks (SYR-RWCFE)

- **Issue chats** (the lease path's runs) migrate through the same entry point, by task
  or issue. Before anything else the issue's lease moves to the task that will carry on on
  B (`MoveIssueLease`), renewed while the repos move. The chat on A is closed with the
  grace period (marked stopped when A is offline), its task ended as canceled, and its
  open attempt closed. B gets a new task and a new chat of the issue (B's own account, a
  new agent session), the issue's next attempt (cause migration), and the handoff note as
  the chat's first message.
- **Multi-repo tasks**: every repo is captured and restored together; the result lists
  every repo (`repos`).
- **Rollback**: a restore that fails in any repo removes the checkouts it made in the
  others; an issue chat's issue gets its lease back when the old chat never stopped, else
  it is released (to failed when it was running, otherwise to its prior status), and the
  failed attempt (category migration, the stage and the reason in its detail) is the
  issue's next.

## Review decisions (2026-11-28)

1. Direct transfers use the system sshd only for now; everything else relays through the
   hub. The built-in endpoint stays deferred.
2. Peer lines are added on the first transfer between a pair, not for every pair at join.
3. Grants expire after 10 minutes, and the receiver stages the data, then moves it into place.

## Follow-up issues

SYR-DRQAZ-fleet-ssh-keys (daemon keys, peer lines, grants) and SYR-M32P9-transfer-path
(probe, direct / relay, audit) are the implementation once this is agreed.
