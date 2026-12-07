# Fleet transfer channel (design)

Status: agreed 2026-11-28 (SYR-5H78D, under SYR-PT1ZS). Keys, peer lines and grants are
built (SYR-DRQAZ: `internal/transferkey`, `internal/hubkey/peer.go`,
`internal/controller/transfer_auth.go`); the encoding is built (SYR-H41JX:
`internal/transfer/encoding`); execution is built (SYR-M32P9: `syred receive`, the probe,
path selection, the relay and audit; see Execution).

## Problem

Moving a repo bundle or a worktree between machines (task migration, SYR-M7HZ5) goes
through the hub today. When the hub is a laptop on hotel Wi-Fi that hop is slow or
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
   `{transfer_id, from, to, kind (bundle | worktree), encoding (none | zstd), dest (a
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
   the hub** (the bytes ride the worker link, chunked, with the same transfer id).
5. Both ends report the result; the hub audits issuance, path (direct / relay), size, time
   and outcome. B moves the staged data into place only when the hub says the transfer
   completed and only into the destination B itself owns (a worktree it provisions).

## Encoding

Decided 2026-11-28 (SYR-H41JX). Built as `internal/transfer/encoding`; SYR-M32P9 uses it
on both paths.

- **What is compressed.** Git bundles go as they are (`encoding: none`): they are already
  zlib-compressed packfiles, and compressing them again costs CPU for nothing. Worktree and
  WIP tarballs stream through zstd (`encoding: zstd`, `github.com/klauspost/compress/zstd`,
  pure Go) at level 3. The hub sets the encoding from the kind; a bundle grant with zstd is
  malformed. A worktree grant may say `none` (kept for tests and for content known to be
  compressed already), but the hub doesn't issue one today.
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
  `BenchmarkWorktreeTarball`, Apple M4): level 1 (= 2 in klauspost) 3.8x at 435 MB/s on one
  core (536 MB/s on ten), level 3 4.2x at 400 MB/s (483 MB/s on ten); decoding about
  1.9-2.0 GB/s. Both are far faster than any WAN, so level 3's smaller stream wins.
- **Relay and double compression.** Relayed chunks ride the worker websocket. That link
  has no permessage-deflate today (SYR-SFYXV is deferred until measured), so there is no
  double compression and nothing to build now. If SYR-SFYXV turns it on: measure deflate's
  CPU on zstd chunks (`coder/websocket` has no per-message switch), and either accept it
  (deflate gives up quickly on incompressible data) or carry relay bulk on a separate
  websocket with compression off. That separate socket is not built now.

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
| Eavesdropping | SSH encryption; relay rides the TLS worker link |
| Host impersonation | Host keys pinned as for the hub's attach; first use takes them from the hub's record of each machine |

## Reachability

The hub picks direct when it has an address for B that A should reach: the SSH target it
installed B over, or a Tailscale/LAN address in B's facts on the same tailnet/subnet as A.
It does not probe ahead of time; the transfer's own connection is the probe, with a short
timeout and the relay as the fallback. Results feed placement later (prefer pairs that
connect directly).

As built (SYR-M32P9): every direct attempt's outcome goes into a per-pair cache (a pair
that connected is trusted for 10 minutes, one that did not is skipped for 2), so a pair
that just failed goes straight to the relay. `Hub.ProbeTransfer` (and
`POST /api/transfers/probe`) runs an explicit probe for placement: A runs the same ssh
with a probe line instead of a grant, and B's `syred receive` answers once it has checked
that B's identity, the hub's grant key and A's peer line are there; nothing is spent or
staged. Machine facts carry no Tailscale/LAN address yet, so the address is the SSH target,
else the hostname B's daemon reported, else one the caller names (`MoveRequest.DirectTarget`).

## Execution (SYR-M32P9)

Built in `internal/controller/transfer_exec.go` (hub), `internal/worker/transfer_exec.go`
and `transfer_receive.go` (daemon), `internal/transfer/payload` (sender data) and
`internal/transfer/stage` (receiver staging); the message flow is documented in
`internal/protocol/transfer_exec.go`. Choices made where the design was silent:

- **The API.** `Hub.MoveRepoState(MoveRequest)` moves a bundle (refs of a repo on A; the
  checked-out branch by default) or a worktree tarball (A's work tree: tracked and untracked
  files that are not ignored) to B and returns where it landed. Task migration (SYR-M7HZ5)
  calls it; `POST /api/transfers` exposes it to operators and tooling.
- **Prepare first.** A writes the bundle or tarball into its outbox
  (`<state>/transfer-outbox/<move id>`) before the grant is signed, so the grant's
  `max_bytes` is the exact decoded size and B's free-space check is exact.
- **Paths, in order (updated SYR-RQQSE).** By default, Syre never pushes temporary refs to
  a user's git remote (which can trigger CI/webhooks or fail on protected remotes):
  (1) *Direct* (skipped automatically for same-`HostGroup` host↔guest pairs such as Windows
  ↔ WSL, and for host-proxied guests with no `SSHTarget`) and (2) *relay* share one grant:
  A tries ssh, and relays when the connection fails before B accepted the grant (a refusal
  after acceptance, such as a stream over the cap, is final). (3) *Shared remote* (bundles
  only, opt-in via `MoveRequest.Paths` containing `remote`): A pushes the refs to
  `refs/syre/transfer/<move id>/…`, B fetches them into its checkout and checks the commits,
  then A deletes them from the remote. A path can be skipped by the cache (above) or limited
  by the caller (`MoveRequest.Paths`).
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
  outbox after two hours. Applying the staged data to a worktree B provisions is SYR-M7HZ5.
- **Verification.** A bundle passes `git bundle verify` and then `git bundle unbundle` into a
  throwaway bare repository next to it (verify checks only the header and prerequisites;
  unbundle runs index-pack over every object, and must yield a ref). A tarball is read to
  the end and accepted only when every entry is a regular file, a directory or a symlink
  with a clean relative name that stays inside the tree.
- **Relay.** Chunks are binary frames `[0x10][transfer id][seq][≤256 KiB encoded bytes]`
  (128 KiB as sent). The hub forwards a chunk only on a relay it arranged, opened by the
  machine the grant names (it redeems the grant against that machine's registered key on
  open), and counts the bytes; it never decodes them. Flow control: at most 16 chunks in
  flight, B acks every 4, and a relay with no progress for 60 s fails. B feeds the chunks in
  order to the same decoder and staging as the direct path; a gap, a reorder or a close
  whose counts don't match fail it with `ErrCorrupt`.
- **Audit.** Each move is one `transfer.complete` or `transfer.failed` event: the actor,
  machines, kind, repo/dir and refs, encoding, path, encoded/decoded (and relayed) bytes,
  duration, outcome, the refusal, and every path attempted or skipped with its reason.
  Probes are audited as `transfer.probe`.

## Task migration (SYR-M7HZ5)

Built in `internal/controller/migrate.go` (hub: `FleetService.MigrateTask`, `POST
/api/tasks/{id}/migrate`) and `internal/worker/migrate.go` (daemon); the messages are in
`internal/protocol/migrate.go`. A task moves from A to B in five steps:

1. **Stop** the session on A (a cancel with the request's grace period) unless it already
   ended. A's worktree is never touched by a migration, whatever happens later.
2. **Capture**: `migrate.inspect` on A says what the work tree holds (branch, head, remote,
   files changed since the task's base commit, uncommitted files). The branch goes as a
   bundle through `MoveRepoState` (shared remote, then direct, then relay); a worktree
   tarball follows only when there are uncommitted or untracked files.
3. **Provision** on B, before the bundle moves: `migrate.checkout` uses the checkout B
   reported, else clones A's remote (so the shared-remote path can carry the commits:
   `MoveRequest.ReceiverRepo` names the fresh clone), else creates an empty repository
   that keeps A's remote URL. `migrate.apply` then brings the commits in (from the staged
   bundle, or the refs the remote path fetched), makes Syre's checkout of B's checkout on
   the branch at exactly those commits, `<workdir root>/.syre/checkouts/<task sid>-m<attempt>/<repo>`
   ([checkouts.md](checkouts.md)), writes the tarball's files over it and deletes the
   tracked files A had deleted. It refuses entries into `.git`, through a symlink, or
   outside the tree, and removes the staged data either way. The branch is the checkout's
   own: B's branch of that name is never moved, and one the user has checked out on B is
   no obstacle.
4. **Start** on B: a new task pinned to B in that checkout (same agent, model, mode,
   origin, issue and work key; not A's account), with a handoff note as its prompt: the
   task, why it moved (and the failure category), the branch and head, the files changed,
   the last updates of the previous session and its summary. No driver resumes its own
   session on another machine (sessions live in each machine's own files), so the result
   says a new session started (`resumed: false`).
5. **Attempt**: a new attempt row, `cause = migration`, `prev_attempt_id` the task's
   latest attempt, `detail` where it came from. It is the new task's next number for an
   ad-hoc task (the lineage keeps counting: 1 on A, 2 on B) and the issue's next for a
   task on an issue; it stays open until the new task ends.

A failure at any step removes what was set up on B, records the attempt as failed
(`failure_category = migration`, on the old task, with the stage and reason in `detail`),
and leaves the old task stopped, where the user can migrate it again or requeue it.
Each migration is one `task.migrate` or `task.migrate.failed` audit entry (moves, paths,
bytes, attempt, files), an `action/migrate` fleet event on both tasks' timelines, and a
`migration` task event on each task.

A `failure_category` given for a task that is still running is stored on the attempt
the stop closes (failed with that category, not canceled), so a migration that then
succeeds teaches a learned placement rule (SYR-KX2YR) like one after a failed run.

### Issue chats and multi-repo tasks (SYR-RWCFE)

- **Issue chats** (the lease path's runs, whose chat events own the issue's attempt
  rows) migrate through the same entry point (`MigrateTask`, the REST route, and
  `manage_work action=migrate`, by task or issue). Before anything else the issue's
  lease moves to the task that will carry on on B (`MoveIssueLease`: only when the
  lease is free or the old task's, never a done issue), so the old chat's cancelled
  turn no longer drives the issue and the scheduler can't restart it meanwhile; the
  lease is renewed while the repos move. The chat on A is closed with the grace period
  (waiting until it is no longer busy), its task ended as canceled, and its open attempt
  closed here (canceled, or failed with the request's category). B gets a new task and a
  new chat of the issue (B's own account for the agent, no agent session: none resumes
  across machines), the issue's next attempt (cause migration, linked to the previous
  one), and the handoff note as the chat's first message. The note's "last updates"
  include the old chat's messages and tool calls.
- **Multi-repo tasks**: each repo's work tree is inspected, provisioned, moved (bundle,
  tarball) and applied in turn, and the result lists every repo (`repos`).
- **Layout on B**: an issue chat, and any task with several repos, gets
  `<workdir root>/.syre/checkouts/<issue sid>/<repo>` (a multi-repo task without an issue
  uses its task sid), where the chat's bindings find and reuse it; a single-repo PTY
  session gets `<workdir root>/.syre/checkouts/<task sid>-m<n>/<repo>`. The hub remembers
  each repo's checkout on B for the chat's bindings until B reports it. Syre's checkout of
  the same repository already at that path (an earlier run of the issue on B) is reused:
  what it had uncommitted is stashed (`syre: left in ... by an earlier run`), the commits
  are fetched into it through `syre-local`, its branch is moved to them (never over
  commits the moved work lacks) and the tarball restored.
- **Rollback**: a failure in any repo sends `migrate.undo` to B for every repo set up so
  far, newest first: the checkout it made (not one it reused; only a checkout in B's
  layout is removed), and a repository it created (`git init`, marked `syre.migrateCreated`); clones are
  kept. An issue chat's issue gets its lease back when the old chat never stopped,
  else it is released (to failed when it was running, otherwise to its prior status),
  and the failed attempt (category migration, the stage and the repo in its detail) is
  the issue's next.

## Review decisions (2026-11-28)

1. Direct transfers use the system sshd only for now; everything else relays through the
   hub. The built-in endpoint stays deferred.
2. Peer lines are added on the first transfer between a pair, not for every pair at join.
3. Grants expire after 10 minutes, and the receiver stages the data, then moves it into place.

## Follow-up issues

SYR-DRQAZ-fleet-ssh-keys (daemon keys, peer lines, grants) and SYR-M32P9-transfer-path
(probe, direct / relay, audit) are the implementation once this is agreed.
