# The git host (design)

Status: built (F5): smart HTTP, SSH, mirrors on machines, `syre backup` and `syre restore`;
F8 part a added polling of repos with an external remote ([Pushes made outside
Syre](#pushes-made-outside-syre)). Linked from [factory.md](factory.md); a domain as
[modules.md](modules.md) describes.

The hub can host a project's repos itself, so a project needs no GitHub, GitLab or
Forgejo: the code, its pipeline runs, its releases and its deploys all live with the
hub (plan decision 7: git is served over smart HTTP and SSH, both by the hub). The hub
becomes the only copy of the code, which is why backup and mirroring ship in the same
phase.

## A hosted repo

A repo's **identity** is what it is known by (`store.RepoIdentity`): `remote`, its remote
URL (a forge, another server, a path for a repo that lives only in checkouts), or
`hosted`, the hub that hosts it. A hosted repo has **no remote URL of its own**
(`repos.remote_url` is `''`; a CHECK keeps identity and URL consistent). Each machine
is given a URL for it **on the hub's current address, when work is dispatched**, so the
hub moving (Settings → Network's rebind, a new public URL) never orphans it:

| Machine | The hub's address it gets |
|---|---|
| Joined with a code (connects out) | the URL its current link dialed (`http(s)://<Host of its /ws/worker request>`) |
| The hub's own machine (local socket) | the hub's loopback address and port |
| Added over SSH | `public_url`, else the hub's address on the network; with the hub on loopback only, the work fails saying so |

A person gets the URL on `public_url`, else the address their browser used (Projects and
repos shows it, `clone_url` in the REST views). When the hub serves SSH, the views also
carry `ssh_url`, `ssh://<that host>:<the SSH port>/<project>/<repo>.git`. Machines always
use smart HTTP.

The **URL** is `/git/<project>/<repo>.git`: the current names of the repo and of the
project it was created in (or, once it left that project, its first). A project or a
sid works in either segment. A hosted repo's name is one URL segment (letters, digits,
`.`, `_`, `-`) and unique in its project.

**On disk** the bare repository is `<git dir>/<project sid>/<repo sid>.git`, fixed when it
is created whatever the repo or project is renamed to. `<git dir>` is `[git] dir` in
`hub.toml` (`$SYRE_GIT_DIR`), by default `<home>/git` next to the database. A bare repo
logs every ref update (`core.logAllRefUpdates = always`: `git reflog` recovers a forced
push), checks pushed objects (`receive.fsckObjects`) and never runs `gc` by itself.
Table `hosted_repos` (`internal/githost/githostsql/schema.sql`): repo id, the project
it was created in, the directory, every ref as last recorded (`refs_json`).

A deleted repo (or a project deleted with its only repos) is not deleted from disk: its
directory moves to `<git dir>/deleted/<repo sid>-<time>.git` (the hub may have been its
only copy), and a person removes it from there.

**Creating one.** `POST /api/projects/{id}/repos` with `{"hosted": true, "name": "api"}`
(and optionally `default_branch`, `pipeline`, `delivery_mode`, `merge_style`,
`import_url`). Projects and repos → Add repo → *Hosted by Syre* in the web app.
`import_url` is a repository the hub can reach (an https, http, ssh or git URL, never a path on the hub: push a local repository instead): its
branches and tags are fetched into the new repo once, as `git push --mirror` would, and
HEAD follows its default branch. A person can import from their own machine instead by
pushing to the new repo: `git push --mirror <clone URL>`. Either both the repo and its
bare repository exist afterwards or neither does. There is no MCP action for it:
`manage_work add_repo` takes a remote URL, and a `hosted` field does not fit the MCP
schema budget (2,492 of 2,500 tokens); it is REST and the web app only.

## Smart HTTP

On the hub's own listener (`internal/githost/githosthttp`), mounted at `/git/`:

| Request | |
|---|---|
| `GET /git/<project>/<repo>.git/info/refs?service=git-upload-pack` | the refs advertisement for clone and fetch |
| `GET …/info/refs?service=git-receive-pack` | the advertisement for push |
| `POST …/git-upload-pack` | clone, fetch (`application/x-git-upload-pack-request`) |
| `POST …/git-receive-pack` | push |

The hub drives the installed `git` (`git upload-pack|receive-pack --stateless-rpc
[--advertise-refs] <dir>`, through `internal/executil`), streaming both ways and flushing
each write. A gzip request body (git compresses large ones) is decompressed; the
client's `Git-Protocol` header is passed on as `GIT_PROTOCOL`, so protocol v2 works (a v2
advertisement has no `# service=` line). The dumb protocol is not served. Each request is
bounded by `[git] timeout_minutes` (30) and its body, after gzip, by `[git]
max_request_mb` (2048). A POST must carry git's own content type, which no browser sends
cross-site without a CORS preflight the hub never grants.

## Who may read and write

Git authenticates with **HTTP Basic, the password being a token** (the user name is
ignored; a token as the user name with no password works too), or a bearer token. The
token is one the hub already knows; a browser session never authenticates a git request.

| Credential | Principal | Clone, fetch | Push |
|---|---|---|---|
| A person's device credential (`syre login`), the recovery key, a trusted Tailscale identity; anyone with `--no-auth` | person | yes | yes |
| A machine credential (`smc_…`) | machine | yes | yes |
| An MCP credential | mcp | yes | **no** (403): the Orchestrator's credential is not a way around Review |

No credential, a wrong one, a revoked or a removed machine's: 401 with
`WWW-Authenticate: Basic`, so git asks its credential helper. There are no per-project
grants: every authenticated principal may read every hosted repo, as every person sees
every project today. The decision is `githost.Authorize(hubapi.Principal, GitService)`;
the transport only authenticates (`hubapi.Authenticator`, implemented by the hub's
`tokenAuth` over its device, machine and MCP credentials, the same one the
[registry](registry.md) uses). An agent on a machine can push
with that machine's credential (it runs as the same user), exactly as it can with the
user's own forge credentials on a repo with a remote; delivery and Review are what
keep unreviewed work off the default branch, not git permissions.

**People** use `syre git-credential` as git's credential helper: it answers `get` with
the device credential `syre login` saved for that hub (the recovery key for a hub on
this machine they never logged in to). Once per hub:

```
git config --global credential.http://hub.example:8420.helper '!syre git-credential'
git clone http://hub.example:8420/git/Factory/api.git
```

**Machines.** syred's clones of a hosted repo (`<workdir root>/.syre/clones/<repo id>`) are
made with `syred git-credential` as their only credential helper (an empty
`credential.helper` first drops the user's own), which hands git that identity's machine
credential; agents' fetches in the checkouts and the delivery's push use it. A machine
that joined with a code has its credential already. The machines the hub attaches to
itself (its own, over SSH) have none, so the hub mints one for each when it links
(source `git`, revoking the one it minted before) and sends it as
**`githost.credential`** (`protocol.GitCredential`, its value a `protocol.Secret` that
never prints); syred keeps it with its identity (`credentials/<worker id>`). A clone
syred made before is pointed at the URL the hub gives now (`git remote set-url`) each
time work uses it.

## Pushes become events

A push is compared ref by ref **in Go, around `git receive-pack`**, with no hook scripts:
pushes to one repo are serialized (a lock per repo), and when receive-pack ends the refs
on disk (`git for-each-ref`) are compared with the refs last recorded. The difference
is recorded with a **`githost.RefsUpdated`** event in one transaction (repo, project, the
bare repo's HEAD branch, who pushed, each changed ref's old and new commit; `""` for a
created or deleted ref). What landed is recorded even when receive-pack failed part way.
When the hub starts, every hosted repo is compared the same way, so a push whose record
a stopped hub lost is published then. An import is recorded like a push.

**The pipeline domain subscribes to `RefsUpdated`** (`pipeline.run-pushed-commit`) and
queues a run (trigger `push`, keyed by the event and branch) at the new head of the
repo's default branch, for **any** push: the delivery's direct merge, a person's push,
an import. Another branch, a tag, a deleted branch and every branch under `syre/` start
nothing. For a hosted repo the delivery's own `events.MergeLanded` starts no run (the
pipeline domain skips hosted repos there), so a merge is one run, not two; MergeLanded
is still published, for the incident domain's record of the fix.

## Pushes made outside Syre

A repo with an **external remote** (GitHub, GitLab, any git server) is pushed to by people
and other tools, not only by Syre's delivery. The hub adds no public endpoint for a
webhook (plan decision 6), so the git host **polls** (`internal/githost/poll.go`):

- Every `[git] poll_seconds` (60 by default; `-1` turns it off) it reads the default
  branch head of every repo with a remote that is not hosted: the repo's configured
  default branch, else the remote's `HEAD`. The read is **`git ls-remote`**, the cheapest
  way that works for any remote: one small request (protocol v2 sends only the refs asked
  for), no forge API and so no API rate limit, and SSH remotes too. A repo seen the first
  time is recorded only: what was there before Syre looked is not a push.
- **When the head moved**, the new head is recorded (table `remote_heads`: repo, branch,
  sha, failures, error, checked, next and changed times) with a **`RefsUpdated`** of
  `Polled: true` (the repo and its project, the branch, its old and new commit) in one
  transaction: the event a push to a hosted repo publishes. The pipeline domain's
  subscriber queues a run at the new head (trigger `push`). The mirror subscriber ignores a
  polled event (only hosted repos have mirrors).
- **Backoff.** A read that fails (the remote is unreachable, a credential is refused, the
  branch is gone) is retried after the interval doubled per failure in a row, at most 30
  minutes; the first failure is logged, the error is recorded with the head, and a success
  clears it.
- **Credentials.** git reads the remote with the hub machine's own configuration
  (credential helpers, SSH keys), never prompting (`GIT_TERMINAL_PROMPT=0`). When a person
  stored a token for an HTTPS remote's host (`PUT /api/forges/{host}/token`), it goes to
  git as an `Authorization` header in git's environment (`GIT_CONFIG_*`), never on its
  command line; a token inside a remote URL is redacted from errors.

**A commit Syre delivered itself is built once.** Delivery's merge is pushed to the remote
and published as `events.MergeLanded`, whose run the pipeline domain queues (trigger
`merge`). The git host subscribes too (`githost.note-delivered-head`): it records the
merge's commit as the repo's known head (or, when the forge did not name the commit, reads
the remote at once), so the next poll sees no change. A poll that comes first (between the
push and the event) still publishes; for a polled change the pipeline domain queues a run
only if no run of that commit exists on the branch, nor one queued by ref that will build
the branch's head when it starts (`pipeline.Request.Once`). Either way one run. A head that
moved while it was recorded is kept (a poll and a merge record under one lock per repo).

## Delivery

`direct` works unchanged: the merge runs on the machine that worked the issue, in its
clone of the hub's repo, and pushes to the hub (with its machine credential). A hosted
repo always pushes (`hasRemote`), even when the machine cannot be asked about its
checkout. Pull request modes need a forge: `pr_merge` and `pr_open` are refused for a
hosted repo when set on it (REST 400 that says so), and a project's or the fleet's PR
mode resolves to `direct` for it. Review stays in Syre's Review panel (the strategy
doc's out-of-scope item 1). `keep_branch` works.

## Where hosted repos are handled

Every place that read a repo's remote URL: checkout bindings (`taskRepoBindings`, issue
runs), placement locality (a hosted repo can be cloned anywhere the hub is reachable,
`repoCloneable`), the queue view, pipeline runs (`fleet.Checkout{RepoID}`, the hub's
dispatcher puts the machine's URL in `fleet.Placement.RemoteURL`), delivery
(`resolveDelivery`, `repoOfRemote`), forge lookups (never for a hosted repo: it has no
PR mode), CI waits, discovery (a clone of a hosted repo is not offered as a new repo),
the repo list's checkouts and a machine's folder → repo mapping (a clone is recognized
by its URL path `git/<project>/<repo>`, whatever host it names). Moving a chat's
checkout to another machine (migration, transfer) still uses the sending machine's
URL: both machines must reach the hub on the same address.

## SSH

Off until `[git] ssh_listen` is set in `hub.toml` (`":2222"`, say); the hub then serves
the same repos over SSH on that address (`internal/githost/githostssh`, on
`golang.org/x/crypto/ssh`: plan decision 7, departure 2, no `wish`). The server is git's
and nothing else's:

- **Public keys only.** A key is a principal through the hub's
  `githostssh.Authenticator` (`gitSSHAuth`): a **machine** signs in with its fleet
  identity, the transfer key pair its syred already has (`internal/transferkey`; the hub
  learned the public key from `worker.hello` into `transfer_keys`, and removing the
  machine deletes it; a machine that joined with a code and whose credentials were all
  revoked is refused, as over HTTP); a **person** with a key they added under **Settings → Devices**
  ("Git over SSH", REST `/api/git/ssh-keys`, table `git_ssh_keys` in the domain's schema
  file). With `--no-auth` any key is the person "local", as any HTTP request is. There is
  no MCP principal over SSH: an MCP credential is a token, and adding a key is a person's
  route.
- **One request.** A session takes `env GIT_PROTOCOL` (protocol v2 passes through) and
  one `exec` of `git-upload-pack '<path>'` or `git-receive-pack '<path>'`, quoted as git
  quotes it. The path is `<project>/<repo>[.git]`, a leading `/` allowed: exactly two
  segments, no `.`/`..`, no `\`, no control characters, nothing starting with `-` or
  `~`. It is resolved by name or sid (`Service.Resolve`), never as a file path, so no path
  reaches the disk. `git-upload-archive`, a shell (answered with a one-line "no shell"),
  a pty, subsystems, port and agent forwarding are refused.
- **The same code as HTTP.** The conversation is piped to `Service.Serve` with
  `Stateless: false` and the channel as stdin/stdout: `Authorize` (people and machines
  write, read is any principal), the per-repo lock of a push, and the ref comparison that
  records `RefsUpdated` (with the pusher, `ssh key <name>` or the machine) are the ones
  smart HTTP uses. git's exit status goes back as the session's; a refusal is a `fatal:`
  line on stderr and status 128.
- **Bounds.** At most 64 connections at once (more are closed), 30 s for the handshake
  and for the exec to arrive, a connection idle for 10 minutes is closed, and git runs
  under `[git] timeout_minutes`. x/crypto's default key exchanges, ciphers and MACs; the
  server version is `SSH-2.0-Syre`. The hub waits for open sessions at shutdown before it
  closes its database.
- **Host key.** ed25519, made once into the Syre home next to the database
  (`syre-git-host-key`, 0600, and `.pub`). Settings → Devices shows its SHA256
  fingerprint, and so does `syre status`; a client checks it the first time ssh asks.

```
git clone ssh://hub.example:2222/Factory/api.git
```

## Mirrors

A hosted repo may be **mirrored to one machine** (Projects and repos → the repo → "Mirror
on"; REST `PUT /api/git/repos/{repo}/mirror {machine}`, `""` stops). That machine's
syred keeps a bare copy at `<syred state dir>/mirrors/<project sid>/<repo sid>.git` (the
hub's own layout, so renames never move it), ref for ref equal to the hub's: a second
copy of the code on another disk.

**How it syncs.** After every `RefsUpdated` (subscriber `githost.mirror-pushed-refs`),
the hub writes a git bundle of what the mirror lacks, incremental against the refs the
mirror last confirmed (`git bundle create --all ^<confirmed>…`), into its blob store and
sends **`githost.mirror`** (`protocol.GitMirror`: a sync id, the bundle's digest and
size, every ref the mirror must end with, HEAD's branch). syred downloads the bundle over
its link (`blob.get`, scoped to the sync id: the hub admits only that machine's pending
bundle), checks it (`git bundle verify`), unbundles it, then moves every ref in one
`git update-ref --stdin` transaction (refs the hub no longer has are deleted) and points
HEAD; it answers **`githost.mirror.synced`** (spooled, final_status) with the refs it now
has. Nothing to send (a deleted branch, a ref moved to a commit the mirror has): no
bundle, only refs. **Everything travels on the link**, so a machine that cannot reach the
hub's HTTP port (the hub attaches to it over SSH) mirrors as well as one that joined;
this was chosen over a `git fetch` from the hub for that reason, and because the bundle
is deterministic (the hub decides what the copy holds).

**Lag and recovery.** The mirror's state is `pending` (asked, not answered: the machine
may be offline), `synced` or `failed`, with when the hub last asked and when the mirror
last confirmed; the repo views carry it as `mirror` and the web app shows "in sync, 5 min
ago" or "catching up since …". A machine that links while a sync is pending or failed is
sent it again (a fresh bundle). An answer to a sync a newer push replaced is ignored. A
mirror that lacks what an incremental bundle assumed (its directory was deleted) says
so (`missing`), and the hub forgets what it confirmed and sends everything once. A
pending sync's bundle is pinned in the blob store (`blob.Referrer`); afterwards the
retention sweep removes it.

## Shadow repos

Next to the hosted repos, `<git dir>/shadow/<repo id>.git` holds each repo's chat turn
snapshots, for every repo Syre works in, hosted or not ([snapshots.md](snapshots.md)). The
git host makes them with the same bare-repo machinery (`Service.Shadow`, `DeleteShadow`,
`GCShadow`) for the snapshot domain; no URL serves them, and a hosted repo's shadow
borrows its objects (`objects/info/alternates`). `syre backup` does not include them.

## Backup

The hub is the only copy of a hosted repo's code, so `syre backup` ships with the git
host. Run it on the hub's machine, while the hub runs or not:

```
syre backup [--out dir] [--blobs] [--config hub.toml]
syre restore syre-backup-20261206T150405Z.tar.gz        # into an empty Syre home (--home)
```

`syre backup` writes **one archive**, `syre-backup-<UTC time>.tar.gz`, **mode 0600**
(`internal/backup`):

| In the archive | |
|---|---|
| `manifest.json` | format, syre version, schema checksum, time; every file's size and SHA-256; each hosted repo's dir, HEAD and refs; the blob store's list |
| `hub/syre.db` | the database, a consistent snapshot: `VACUUM INTO` reads one transaction while the hub writes on (WAL) |
| `hub/hub.toml` | the hub's configuration, when it has one |
| `hub/…` keys | the secret key (`syre-secret.key`: it decrypts the database's secrets), the tokens file (the recovery key), the transfer grant key, the hub's SSH key and the git SSH host key |
| `git/<project sid>/<repo sid>.git.bundle` | `git bundle --all` of each hosted repo the snapshot lists (an empty repo has none) |
| `blobs/<sha256>` | with `--blobs`, the blob store's blobs (pipeline artifacts); always listed in the manifest |

**The archive holds the hub's secrets**: anyone who has it can read the database's
encrypted secrets (deploy secret sets, LLM keys) and sign in with the recovery key. Keep
it as you keep the Syre home. A secret key given in `$SYRE_SECRET_KEY` instead of a
file is not in it (the manifest says so); restore with the same value. Not in it:
`<git dir>/deleted` (repos deleted from Syre), saved sessions, `signals.db`, and the
syred state that shares the home (a machine's own identity).

A bundle is written after the snapshot, so it may hold a push the database has not
recorded; the restored hub records and publishes that push when it starts
(`Service.Reconcile`), as after any stop.

`syre restore <archive>` refuses a Syre home that is not empty (or missing), checks
every file against the manifest (a truncated or altered archive is refused before
anything is placed, as is a path that would leave the home), refuses a backup of another
schema (restore it with the build that made it), puts `hub.toml` in the home, then the
database, keys, each repo (`git init --bare` with the hub's settings, `git fetch` of its
bundle, its refs checked against the manifest) and the blobs where that `hub.toml`
places them. Then start the hub (`syre serve` or `syre setup`). Machines that joined
reconnect with their credentials when the hub is reachable on the same address; the
machines the hub attaches to over SSH accept it because its SSH key came back.

## Configuration

```toml
[git]
dir = "/srv/syre/git"     # default <home>/git
max_request_mb = 2048     # one push, after gzip
timeout_minutes = 30      # one git request
ssh_listen = ":2222"      # git over SSH; unset (the default): off
poll_seconds = 60         # read repos' external remotes for outside pushes; -1: never
```
