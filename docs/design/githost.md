# The git host (design)

Status: smart HTTP built (F5 part a). SSH, `syre backup` and mirroring are part b.
Linked from [factory.md](factory.md); a domain as [modules.md](modules.md) describes.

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
repos shows it, `clone_url` in the REST views).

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
`import_url` is a repository the hub can reach (a URL, or a path on the hub): its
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
every project today. The decision is `githost.Authorize(Principal, GitService)`; the
transport only authenticates (`githosthttp.Authenticator`, implemented by the hub's
`gitAuth` over its device, machine and MCP credentials). An agent on a machine can push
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

**Machines.** syred's clones of a hosted repo (`<workdir root>/.syre/clones/<repo>`) are
made with `syred git-credential` as their only credential helper (an empty
`credential.helper` first drops the user's own), which hands git that identity's machine
credential; agents' fetches in the worktrees and the delivery's push use it. A machine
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

## Delivery

`direct` works unchanged: the merge runs on the machine that worked the issue, in its
clone of the hub's repo, and pushes to the hub (with its machine credential). A hosted
repo always pushes (`hasRemote`), even when the machine cannot be asked about its
checkout. Pull request modes need a forge: `pr_merge` and `pr_open` are refused for a
hosted repo when set on it (REST 400 that says so), and a project's or the fleet's PR
mode resolves to `direct` for it. Review stays in Syre's Review panel (the strategy
doc's out-of-scope item 1). `keep_branch` works.

## Where hosted repos are handled

Every place that read a repo's remote URL: worktree bindings (`taskRepoBindings`, issue
runs), placement locality (a hosted repo can be cloned anywhere the hub is reachable,
`repoCloneable`), the queue view, pipeline runs (`fleet.Checkout{RepoID}`, the hub's
dispatcher puts the machine's URL in `fleet.Placement.RemoteURL`), delivery
(`resolveDelivery`, `repoOfRemote`), forge lookups (never for a hosted repo: it has no
PR mode), CI waits, discovery (a clone of a hosted repo is not offered as a new repo),
the repo list's checkouts and a machine's folder → repo mapping (a clone is recognized
by its URL path `git/<project>/<repo>`, whatever host it names). Moving a chat's
checkout to another machine (migration, transfer) still uses the sending machine's
URL: both machines must reach the hub on the same address.

## Configuration

```toml
[git]
dir = "/srv/syre/git"     # default <home>/git
max_request_mb = 2048     # one push, after gzip
timeout_minutes = 30      # one git request
```

## For part b (SSH, backup, mirror)

- SSH: `[git] ssh_listen`, `golang.org/x/crypto/ssh`, accepting only
  `git-upload-pack '<path>'` and `git-receive-pack '<path>'`. Resolve the path with
  `Service.Resolve(project, repo)`, authenticate the key to a `githost.Principal`
  (machines by their fleet identity, people by keys added under Settings → Devices), and
  run `Service.Serve` with `Stateless: false` and the channel as stdin/stdout:
  authorization, the per-repo lock and the ref events are the same code.
- Backup: every repo is `Service.List()`, at `Service.Path(repo)`, under `Service.Dir()`
  (skip `deleted/`); `Service.Snapshot` reads its refs.
