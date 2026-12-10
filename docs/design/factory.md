# Software factory: build, ship and operate (design)

## Status

**M1, the closed loop (F0 to F4), is implemented.** Pipelines run at a commit and keep
their artifacts; releases go to staging by themselves and to production after one
approval; syred applies them as systemd user units behind a health gate, checks them and
reports failures; an incident rolls a fresh deploy back, files one bug issue, and
Autopilot takes it; the fix goes through Review and one approval, and the incident
resolves. The Ship view shows it, and every Review and deploy approval is timed
([Decision timing](#decision-timing)). The loop runs as a scripted e2e
(`TestClosedLoopM1`: a real syred with the mock agent, fake build, staging and
production machines) and can be run by hand ([Try the loop](#try-the-loop)). Each part
is a domain behind its own contract (F2.5, [modules.md](modules.md)).

**F5, the git host, is built:** the hub hosts repos itself over smart HTTP and SSH, so a
project needs no external remote: a push to a hosted repo (either transport) starts its
pipeline run, machines clone it from the hub with their own credential, and delivery is
direct. Because the hub is then the only copy of the code, `syre backup` writes a
consistent snapshot (database, a bundle per repo, configuration and keys) that `syre
restore` puts into an empty home, and a hosted repo can be mirrored to a machine, kept in
sync over its link after every push ([githost.md](githost.md)).

**F6 part a, the registry, is built:** the hub serves the OCI Distribution API at
`/v2/` over its blob store (`docker login`/`push`/`pull` with a Syre token; repositories
named `<project>/<name>`), passes the OCI conformance suite in CI, and Syre has its own OCI
client (`internal/oci`: push and pull image layouts and the archives runtimes save, to and
from any registry). The blob store has one deletion path, a mark and sweep collector
over every domain's references ([registry.md](registry.md)).

**M2, zero SaaS (F5 and F6), is built:** a pipeline's `[[image]]` is built with the
machine's Podman (or Docker) once its steps passed, every blob of it reaches the hub over
the machine's link, and the hub keeps it in its own registry as `<project>/<name>:<commit>`
([Images](#images)); a deploy file's `kind = "compose"` service runs a compose project of
those images, pinned by digest: the target pulls them over its link, loads them into its
runtime and runs the project as a systemd user unit behind the same health gate, checks
and rollback as a binary service ([Compose services](#compose-services)). A container
service is built, stored, deployed and monitored with no external forge or registry. The
loop is proven by `TestContainerServiceEndToEnd` (the hub with fake machines) and
`TestContainerServiceWithRealSyred` (`SYRE_TEST_PODMAN=1`: a real syred builds with
Podman, pushes, and deploys the project with podman-compose under systemd, then rolls a
failing release back).

**F7 part a, runbooks, is built:** a repo's `.syre/host.toml` (check, apply script,
check again; privileged steps as root through `sudo -n`) is recorded from the reviewed
commits of its default branch, proven twice on a disposable guest of the target's OS
(Podman or Docker; WSL on Windows), and applied by each target's syred, after a person's
approval when it runs steps as root, the environment requires it, or the proof was
unavailable. An approval grants the environment that runbook's exact digest
([runbooks.md](runbooks.md)).

**F7 part b, scheduled maintenance, is built:** a hub table of maintenance checks (disk
space, TLS certificate expiry, backup age, pending security updates, runbook drift),
each with typed thresholds and an interval, run by hub timers that run a missed check
once on waking and survive a restart; checks of a machine go to its syred over the link
and come back spooled. A check that crosses its warn or fail threshold files one issue
per check and target (a chore in the backlog, with the measurement and its recent
results), notes it when it worsens or recovers, never closes it, and is capped per
project like incidents ([maintenance.md](maintenance.md)).

**F8 part a, trackers and forges, is built:** GitHub Issues, Linear and Jira sync with a
project like ka does, polling only, through one contract suite
([trackers.md](trackers.md)); Bitbucket Cloud is a forge like the others; every forge
reports a commit's external CI (`CommitChecks`), with a failed GitHub Actions or GitLab CI
job's log tail as a digest ([forges.md](forges.md#external-ci-commitchecks)); a repo's
release can require its external CI to pass ([External CI and the release
gate](#external-ci-and-the-release-gate)); and pushes made outside Syre to a repo's
external remote are polled and start its pipeline run, while a merge Syre made runs once
([githost.md](githost.md#pushes-made-outside-syre)).

**F8 part b, external registries and alert sources, is built:** GHCR, Docker Hub, ECR
and GAR through Syre's one OCI client with a credential source per host (ECR's password
minted with Syre's own Signature Version 4 signer, GAR's with a service account's JWT
grant, GHCR's from the forge token store), sealed in the hub; the hub pushes a project's
pipeline images to the external repositories it names after each passed run on the
default branch; and a compose service can run an external image pinned by digest, which
its target pulls with a pull-only token it asks the hub for
([registry.md](registry.md#external-registries)). Alertmanager, Datadog and Grafana are
polled for what fires, and an alert mapped to a project's service is an incident like a
failing check: same fingerprint, rollback, issue and resolution
([alerts.md](alerts.md)).

**F8 part c, blob backends, gitops and OpenTofu, is built, and with it M4:** the blob
store can live in an S3-compatible bucket (Amazon S3, MinIO, R2, B2) or a Cloud Storage
bucket, with the disk store's guarantee that a blob is visible only once its bytes
matched its digest, and the same collector ([blobs.md](blobs.md)); an environment can
deploy by **gitops**, where the hub commits a release's image digests into a manifests
repo for Argo CD or Flux (kustomize and yaml edit rules, Argo CD's health as the gate,
rollback by commit) behind the deploy domain's apply seam, whose other implementation is
syred ([gitops.md](gitops.md)); and a runbook step can be an **OpenTofu** module, planned
on the target before a person approves it and applied from that plan
([runbooks.md](runbooks.md#opentofu-steps)). **M4, meet users where they are (F8), is
built:** trackers, forges and external CI, ref polling, external registries, alert
sources, bucket blob stores and gitops environments, none of them asked for by a project
that does not use them.

**M3, Day 2 (F7), is built** with one caveat: taking a fresh VPS from bare to serving by
a reviewed runbook is proven on fresh Ubuntu 24.04 and Debian 12 guests (every step
applied, then satisfied on a second pass), not yet on a real VPS with public DNS and a
real certificate; keeping it healthy afterwards is the maintenance checks.

**D1, turn snapshots and the hub's shadow store, is built:** every Syre-managed checkout
of a chat is snapshotted at the start and end of each turn, the snapshots reach a shadow
repo of the repo on the hub over the machine's link, and the hub serves a chat's turn
diffs, forks a chat from a turn onto any machine and reverts a checkout to a turn, with
the machine asleep for the diffs ([snapshots.md](snapshots.md);
[State between commits](#state-between-commits-d1-to-d5)).

**D2, the review domain, is built (backend):** every verdict on an issue's work is a
round that survives a hub restart (cross-review included), each person's seen files follow
the files' blobs, inline comments on lines of a snapshot become one deterministic Request
changes delivered as the next turn of the issue's chat, and an agent's Change Guide walks
the change (round 2 and later: what changed since the last verdict), all read from the
hub's shadow repo ([review.md](review.md)). The review drawer is to be built in the Solid
app.

**D3, one checkout layout and checkout prep, is built:** every working copy Syre makes for
an agent is a local clone (`git clone`, packs hardlinked; no `git worktree`, so no branch
lock) of the machine's checkout of the repo, at `<work root>/.syre/checkouts/<sid>/<repo>`,
with a `syre-local` remote through which direct delivery merges into the user's repository
without the network (and auto-commits, which the old issue layout never could). A new
checkout is prepared from the repo's `.syre/checkout.toml` at its base commit: linked
ignored files (symlinks; hard links on Windows without symlinks; never a copy) and a
prepare script with a 30 s timeout, whose failure fails the run before the agent starts
([checkouts.md](checkouts.md)).

**D5, provenance (Agent Blame), is built (backend):** when work lands, the hub computes
the delivered patch against the repo's shadow repo (fetching the merged commit from the
machine through the snapshot pull path when it lacks it), attributes each added line to
the turn that last wrote it by chaining the work's turn snapshots and blaming through
them, and keeps the hunks with line fingerprints, the issue's summary and pinned
decisions, in tables no compaction touches. A line blames to its issue, chat and turn,
exactly through git blame, by Syre's `Syre-Issue`/`Syre-Chat` commit trailers, or by
fingerprint after a squash or rebase outside Syre, and always says which; REST, the
Issue/Worker profile's `code_blame` and `inspect kind=blame` serve it
([provenance.md](provenance.md)). The gutter blame is to be built in the Solid app.

Deliberately not yet: static services (the parser refuses them); the runbook and
maintenance screens in the web app (left for the Solid app); the external registries',
alert sources', blob store's, gitops environments' and tofu plans' screens (left for the
Solid app); a cluster client (Kubernetes stays a handoff: [gitops.md](gitops.md)); deploy targets other than Linux; charts in the Ship view;
delivery without a person's Approve (decision 10, revisited with the decision timing);
agents and production on one machine (decision 12); the incident card kind in Decisions
(a capped incident is filed from the Ship view); per-service users and resource limits on
deployed units; resumable artifact uploads; a hub-stored deploy file for repos that
cannot carry `.syre/`.

## What this covers

Syre already plans and builds: the Orchestrator splits work into issues, Autopilot runs
them, the verify gate and Review check them, delivery merges them. This document covers what comes after the merge: a
pipeline run on the commit, its artifacts, a deploy, checks on the running service, and an
incident that files its own bug issue, so the loop closes:

```
issue -> agent -> gate -> review -> merge -> pipeline run -> artifact -> deploy (health gate,
rollback) -> checks -> incident -> bug issue -> (back to the start)
```

The first slice runs that whole loop on a workstation plus one cheap Linux VPS with
builtins only. Git hosting, an OCI registry, host provisioning and third-party adapters
come after it.

Factory code is built in per-domain packages (pipeline, blob, deploy, incident, git
host, and later registry, ...), each with its own Service, store, schema file, REST
handler and syred side, joined by events and a few small interfaces in one composition
root, so that Syre Cloud can later run a domain as a service of its own. How, and the
checklist for a new domain: [modules.md](modules.md).

## Decisions

- **Hub-native core plus adapters.** The hub's SQLite is the source of truth. There are no
  symmetric driver interfaces for trackers, CI, registries and alerting; a third party is a
  sync adapter or a thin client. An interface is added only where two real implementations
  exist (the blob store, with disk and a bucket; the deploy domain's apply seam, with
  syred and gitops).
- **syred applies, agents author.** Only deterministic syred code touches a production
  host. Agents write and test pipeline files, deploy files and runbooks in a checkout, and
  never get a shell on a production machine.
- **Config is TOML.** What is about one repo's code lives in that repo
  (`.syre/pipeline.toml`, `.syre/deploy.toml`, `.syre/host.toml`). What spans repos or
  names machines stays in the hub: environments, targets, secret sets, approval policy.
- **Outbound polling only.** The hub adds no public endpoint. External pushes and alerts
  are polled.
- **JSON over the existing link.** Every factory message is a `protocol` message on the
  hub's WebSocket link and spool, like the rest. No gRPC: hub to daemon traffic costs no
  tokens, so a binary protocol buys nothing.
- **One OCI client.** GHCR, Docker Hub, ECR and GAR all speak OCI Distribution and differ
  only in how a token is obtained: one Go client and a credential source per host.
- **Production waits for a person.** A production deploy waits for an approval card by
  default, with a per-environment opt-out. Staging deploys and health-gate rollbacks need no
  approval. A person also still approves every Review (see [Who is asked](#the-loop-and-who-is-asked)).
- **Agents and production never share a machine.** A production environment accepts only
  `serving` machines. A staging environment may target a `dedicated` machine.
- **`pipeline` means build and test steps on a commit.** The dispatch queue, which used to
  be called the pipeline (the Work view's left rail, `/api/pipeline/queue`), is the
  **queue**: the Work Pipeline panel, `/api/queue`, `QueueItem`.
- **Kubernetes stays a handoff.** A `gitops` deployer commits an image digest to a
  manifests repo for ArgoCD or Flux; Syre has no cluster client.
- **Linux targets first.** Deploy targets are Linux (systemd user units), compose services
  included; Windows and macOS targets are not planned yet. Images are built on Linux
  machines too (the runtime the pipeline needs is found there only).

## Concepts

| Concept | Home | Meaning |
|---|---|---|
| Pipeline | `.syre/pipeline.toml` in a repo | Ordered steps that verify a change and build its artifacts |
| Pipeline run | hub table `pipeline_runs` | One execution of a pipeline at a commit, on one machine |
| Blob | hub blob store | Content-addressed bytes (sha256) |
| Artifact | hub table `artifacts` | A named blob or image a pipeline run produced |
| Service | `.syre/deploy.toml` in a repo | How one deployable runs and how its health is checked |
| Environment | hub table `environments` | A named place a project runs (staging, production), its target machines, secret set and approval policy |
| Release | hub table `releases` | A project's services pinned to commits and artifact digests |
| Deploy | hub table `deploys` | Applying one release to one environment, with outcome |
| Check | derived from `deploy.toml`, run by syred | A health probe, unit state or log signature |
| Incident | hub table `incidents` | A deduplicated failing check, linked to the bug issue it filed |
| Runbook | `.syre/host.toml` in a repo | Idempotent host preparation steps that syred applies, after a proof on a disposable guest ([runbooks.md](runbooks.md)) |
| Maintenance schedule | hub table `maintenance_schedules` | A deterministic check (disk, tls, backup, updates, drift) with warn and fail thresholds, run on an interval; a trip files one issue ([maintenance.md](maintenance.md)) |

## The pipeline file

```toml
# .syre/pipeline.toml
[[step]]
name = "test"
run = "go test ./..."

[[step]]
name = "build"
run = "make dist"
needs = ["test"]
release = true                       # runs on a commit, not at the issue gate
requires = { os = "linux", arch = "amd64" }
artifacts = ["dist/api-linux-amd64"]

[[image]]
name = "api"
containerfile = "Containerfile"
context = "."                        # the build context, a repo directory (default: the root)
target = "runtime"                   # a stage of a multi-stage Containerfile (optional)
args = { VERSION = "1.2" }           # --build-arg (optional)
```

- Steps without `release = true` are the **verification gate**. They run in the agent's
  checkout when a turn ends and feed self-repair ([autopilot.md](autopilot.md),
  "Verification gate and self-repair").
- A **pipeline run** at a commit runs every step.
- `requires` uses the vocabulary of issue hints (`os`, `arch`, `gpu`, `min_ram_gb`,
  `tools`, `machine`; not `agent`, `model` or `effort`) and goes through the same placement
  gate.
- A repo that cannot carry the file (someone else's repo) stores the same TOML in the hub
  as the repo's pipeline: `repos.pipeline`, edited in Projects and repos (each repo's
  Pipeline section) or with `pipeline` on `POST /api/projects/{id}/repos` and
  `PATCH /api/projects/{id}/repos/{repo}`. Same format, one parser; the hub refuses a text
  the parser refuses, and `""` clears it. When set, it is the repo's pipeline and the
  file is not read. The hub sends it to syred on the issue's repo binding
  (`TaskRepoBinding.Pipeline`).
- `[[image]]` builds a container image after every step passed ([Images](#images)).
- The pipeline file replaces the project and repo `verify_cmd` fields, which are deleted.
  `issues.verify_cmd` stays: it runs as a focused extra step (named `issue`) before the
  pipeline's gate steps, because it lets the Orchestrator narrow a check to the issue.
  With neither a pipeline nor a `verify_cmd` there is no gate.

**Parsing** (`internal/pipeline/spec`, `Parse`). Unknown keys are refused, so a misspelt key
cannot silently drop a check, and every problem is reported at once: a step without a
name or with a duplicate one, an empty `run`, `needs` naming an unknown step or the step
itself, a gate step that needs a release step, a cycle (named `a -> b -> a`), an
artifact, Containerfile or build context path that is absolute or leaves the repo, an image
name that is not an OCI repository component (lower case), an artifact glob that
does not parse, and two literal artifact paths with the same file name (an artifact is
named by its file name: [Blobs and artifacts](#blobs-and-artifacts)). Steps run in `needs`
order, otherwise in file order; that order is deterministic. The text is at most 64 KiB.

**Running** (`internal/worker/pipeline`, `Run`). A step is a name, a shell command, a
working directory, extra environment and a timeout. Steps run in order under the machine's
guardrails (and the project's container, when it names one), each in its own process group
that is killed when it runs over. The first failing step stops the run. Output is redacted,
capped at 256 KiB per step and parsed for test results; the result has each step's exit,
duration, output and failing tests, and a digest (`protocol.DigestVerify`: the failing
step's command, name and exit, test counts summed).

**An agent cannot weaken its own gate.** syred reads each repo's pipeline from the
checkout's base commit (`git show <base>:.syre/pipeline.toml`), never from the working
tree. While the run leaves `.syre/` alone that is the checkout's own file. When the run's
diff touches `.syre/` (a commit since the base, a staged or unstaged edit, or a new file,
ignored ones included), the gate therefore still runs the base commit's pipeline: an agent
that rewrites a step to `true`, deletes the file or adds a new one changes nothing about
its own gate. The digest names the repo in `syre_changed`, the hub sets the issue's
`syre_changed` when the run reaches review and comments on the issue, and the issue cannot
skip human review whatever its autonomy policy says: only a person's Approve delivers it
(no policy delivers without one, decision 10), and `optimistic_chaining`, the one autonomy
policy that builds on work still in review, does not treat such an issue as a satisfied
blocker (`blockerSatisfied` in the hub, the same condition in the store's dispatch
queries). Any later policy that lets work deliver or build on unreviewed work must check
`syre_changed` the same way.

The hub cannot read a repo's own pipeline file, so the dispatch packet's `verify:` line
lists the issue's `verify_cmd`, the gate steps of hub-stored pipelines (`repo/step: run`),
and `repo: .syre/pipeline.toml` for repos that carry their own.

## Pipeline runs

A **pipeline run** is one run of every step of a repo's pipeline (gate and release steps)
at one commit, on one machine. It is the pipeline domain's ([modules.md](modules.md)):
`internal/pipeline` (the Service: queue, placement through `fleet.Dispatcher`, step
reports and results, retention), `pipelinesql` (its tables, in its own schema file),
`pipelinehttp` (REST) on the hub; `internal/worker/pipeline` (`Module` and `RunAtCommit`)
on syred. The controller keeps only `inspect kind=pipeline` and the pulse text.

**What starts one.**

- For a repo the hub hosts, a push that moves its default branch (`githost.RefsUpdated`):
  any push, a delivery's direct merge included, at the new head (trigger `push`; the
  merge event itself starts no run for a hosted repo, [githost.md](githost.md)).
- For a repo with an external remote, a push made outside Syre: the git host polls the
  remote's default branch and publishes the same `RefsUpdated` (`Polled`) when it moved
  (trigger `push`). A polled commit that already has a run on the branch (a merge Syre made,
  whose delivery event queued it) is not run again
  ([githost.md](githost.md#pushes-made-outside-syre)).
- For any other repo, the delivery event (`events.MergeLanded`, to which the pipeline domain subscribes): a
  merge into the repo's **default branch** (the repo's
  `default_branch`, else the one delivery resolved). That is a direct merge
  (`deliverDirect`, at the merge commit it reports), a PR/MR Syre merged (`deliverPRMerge`,
  at the forge's merge commit), or a PR/MR the delivery poll sees merged (`pollOnePR`, and
  each repo's PR of a multi-repo issue), at the forge's merge commit (`forge.PR.MergeSHA`;
  when the forge does not name one, as for a GitLab fast-forward, the run takes the
  branch's head and reports the commit it ran). A merge into any other branch, and every
  branch under `syre/` (a stacked PR merged into its blocker's branch), starts nothing.
- A person: `POST /api/projects/{id}/repos/{repo}/pipeline-runs` with `{ref}` (a branch or
  tag) or `{sha}`; neither runs the default branch. The web app's Runs dialog does this.
- There is no MCP action to start a run: `manage_work action=run_pipeline` and its ref field
  do not fit the MCP schema budget (2,494 of 2,500 tokens with `inspect kind=pipeline`), so
  re-running is REST only. The Orchestrator reads runs with `inspect kind=pipeline`.

A second run of a repo at a commit that is still queued or running is not created; the live
one is returned. A merge event delivered twice queues one run (the run is keyed by the
event).

**Placement.** A run is work of class `pipeline`, placed by the scheduler pass (the
domain's `fleet.Queue`, after queued tasks and before new issue runs) through the
placement gate like an issue run: holds, the machine policy (a `serving` machine, or one
whose `allowed_work` leaves out `pipeline`, never gets one), explicit caps and admission.
A run a person starts (trigger `manual`) is a person's work, like a terminal they open:
only the machine policy and an explicit cap hold it, not holds or admission.
The machine must meet the pipeline's `requires`: **the union over its steps** (M1: one
machine runs every step, so steps that name different `os`, `arch` or `machine` values are
refused by the parser; `gpu` if any step needs it, the largest `min_ram_gb`, every tool),
mapped onto the same selector as issue hints. A project that names a container needs a
machine with a container runtime. Machines with a checkout of the repo are preferred; a
repo with no remote runs only where it is checked out. With no eligible machine online the
run stays queued and is placed when one appears (the scheduler looks again when a refusing
machine's heartbeat says it would admit it, and on every hello). A running run holds one of
its machine's slots. Where it went and why is in the placement log (subject
`pipeline:<run id>`).

The hub knows the requires of a hub-stored pipeline. It cannot read a repo's own file, so it
places a repo's run by what a machine last read from it (the latest ended run's requires),
and syred checks the requires it reads at the commit itself: a machine that does not meet
them **refuses** the run (`pipeline.result` state `refused`, with the requires). The hub
puts the run back in the queue placed by them; after three refusals it ends in `error`.

**On the machine.** syred admits the run (directives and the machine policy, as for any
work), then:

1. finds the checkout the hub named, else clones the remote under
   `<workdir root>/.syre/clones/<repo id>` (shared with issue runs; a clone there is fetched);
2. resolves the commit, fetching it from the primary remote when the checkout does not have
   it (a ref is the remote's branch, not a stale local one); a commit that cannot be had
   ends the run in `error`;
3. reads the pipeline at that commit (`git show <sha>:.syre/pipeline.toml`) or takes the
   hub-stored one. No pipeline at the commit: the run is `skipped`. A pipeline that does not
   parse: `error`. Unmet requires: `refused`. None of these makes a checkout;
4. reports every step `pending`, then makes a **detached checkout at the commit** (a local
   clone, [checkouts.md](checkouts.md)) under `<workdir root>/.syre/pipelines/<run sid>/<repo>`
   (the workdir root follows the native filesystem rules: never a Windows mount on WSL);
5. runs every step in `needs` order with the pipeline runner (guardrails as kind
   `pipeline`, the project's container, each step's timeout, redacted output), reporting
   each as it starts and ends, with the end of its output (4 KiB). Steps see
   `SYRE_PIPELINE_RUN`, `SYRE_COMMIT` and `SYRE_REF`. The first failing step fails the run;
   the steps after it are `skipped`;
6. when every step passed, uploads the steps' artifacts to the hub's blob store and waits
   until the hub confirmed each ([Blobs and artifacts](#blobs-and-artifacts));
7. removes the checkout and the run's directory, and reports the result: every step's
   outcome, the run's digest (`protocol.RunDigest`: for a failed run the failing step's
   command, exit, failing tests and output tail, which as text stays within the 250-token
   digest budget) and a passed run's artifacts.

`pipeline.cancel` stops a run (its steps' process groups are killed); syred reports it
`canceled`. A run that syred's own shutdown stopped is reported `error`, not canceled.

**Protocol** (JSON on the machine link; `internal/protocol/pipeline.go`):

| Message | Direction | Payload |
|---|---|---|
| `pipeline.run` | hub → syred | run id and sid, project, repo name, remote URL, the checkout the hub knows on that machine, ref, commit (empty: the ref's head), the hub-stored pipeline TOML, the project's container |
| `pipeline.cancel` | hub → syred | run id |
| `pipeline.step` | syred → hub, spooled | run id, commit, index, name, command, release, state, exit, duration, start and end, output tail |
| `pipeline.result` | syred → hub, spooled (fsynced like a final status) | run id, commit, state, error, requires, every step, digest, a passed run's artifacts (step, name, path, digest, size), start and end |

Step reports and results are spooled ([spool.md](spool.md)), applied once each, and the
applied seq is stored at once, so a run that ends while the hub sleeps is recorded when it
wakes. `worker.hello` lists the runs syred still runs (`active.pipeline`); once the
machine's replay is in, a run the hub placed there that is neither listed nor ended is
ended in `error` (syred restarted). A report for a run that is not running on that machine
(ended, canceled while it was offline, placed elsewhere) is ignored.

**States.** Run: `queued`, `running`, then `passed`, `failed`, `canceled`, `error` (the run
says nothing about the code: no commit, a bad pipeline, a lost machine, a memory shed) or
`skipped` (no pipeline at the commit). Step: `pending`, `running`, `passed`, `failed`,
`skipped`.

**Tables** (hub SQLite): `pipeline_runs` (id, sid `pl…`, project, repo, ref, sha,
`triggered_by` merge or manual, the delivered task, machine, state, error, `requires_json`,
refusals, `digest_json`, `trigger_key` (what makes queuing idempotent), created, started,
finished, updated) and `pipeline_steps` (run, index, name, command, release, state, exit,
duration, started, finished, output tail), in the domain's own schema file
(`internal/pipeline/pipelinesql/schema.sql`): projects, repos and machines are named by id,
never joined. Deleting a repo or project deletes its runs (the domain subscribes to
`events.RepoDeleted` and `events.ProjectDeleted`).

**Surfaces.**

- `inspect kind=pipeline`: with a run as target, the run (repo, ref@commit, trigger, state,
  machine, each step's state and duration, a passed run's artifacts: name, size, short
  digest and step, at most eight; its images: name, size, short digest) and, when it
  failed, the failing step's digest;
  with a project or repo as target (or `repo=` within the project), its recent runs one line
  each (`pl7qk3m api main@1a2b3c4d5e6f failed (build) on node-01 12-06 14:02`).
- Pulse: a failed run on the repo's default branch is a `pipeline_failed` trigger for the
  designated Orchestrator: `pipeline failed: api@1a2b3c4d5e6f build (pl7qk3m)`.
- REST: `GET /api/projects/{id}/pipeline-runs[?repo=&limit=]`,
  `POST /api/projects/{id}/repos/{repo}/pipeline-runs`, `GET /api/pipeline-runs/{id}` (steps
  without their tails), `GET /api/pipeline-runs/{id}/steps/{index}/tail`,
  `POST /api/pipeline-runs/{id}/cancel`.
- Web: Projects and repos, a repo's **Runs**: its runs newest first, and the selected run's
  steps (state, duration, exit, the output tail on opening a step), its digest when it
  failed, a passed run's artifacts with download links, Run pipeline at a ref or commit,
  and Cancel. Live from `fleet.update` kind `pipeline_run`.

**After a run.** A run's end publishes `pipeline.RunFinished` (state, failing step,
whether it ran the default branch, a passed run's artifacts) in the transaction that ends
it. The pulse trigger is a subscriber; the deploy domain subscribes to build a release
when every bound repo's latest run on its default branch passed ([Deploys](#deploys)).

**Retention.** Each repo keeps its last N passed runs (Settings → Storage, 10 by default)
whatever their age; other ended runs go with their steps a while after they end (90 days
by default). See [retention.md](retention.md).

## Blobs and artifacts

A pipeline's steps declare the files they build (`artifacts = ["dist/api-linux-amd64"]`).
After a passing run at a commit they are kept in the hub's **blob store** and recorded as
the run's **artifacts**, so a later deploy (F3) takes a release's binaries from the hub
by digest, whichever machine built them.

**The blob store** (`internal/blob`, the blob domain: the store, the link uploads, the
REST handler `blobhttp`, the sweep; syred's side is `internal/worker/blob`). Content-addressed bytes: a blob is named by its
SHA-256 digest, `sha256:<64 lower-case hex>`. `blob.Store` is an interface (put, get,
stat, delete, walk) with two implementations: the disk, and a bucket
([blobs.md](blobs.md): S3-compatible or Cloud Storage, `[blobs] backend`); the OCI registry
(F6) serves its layers and manifests from the same store, so the store knows nothing
about artifacts. The disk store keeps a blob at `<dir>/sha256/<first two hex>/<hex>`;
`<dir>` is `[blobs] dir` in `hub.toml` (`$SYRE_BLOBS_DIR`), by default `<home>/blobs`
next to the database. A put streams into a temporary file beside the final name, hashing
as it writes, fsyncs, checks the digest and the announced size, and renames it into
place: a blob is only ever visible complete and correct; a mismatch, or more bytes than
`[blobs] max_size_mb` (2 GiB by default), leaves nothing. Concurrent puts of one digest
each write their own temporary file and the first rename wins. Temporary files a crash
left behind are removed when the hub opens the store.

**Artifacts.** When a step's command exits 0, every path it declared must be in the
checkout. A path may be a glob (`dist/*.tar.gz`, `path.Match` syntax per segment), which
names every file it matches (directories are skipped). Each file is an artifact named by
its **file name** (`dist/api-linux-amd64` is `api-linux-amd64`), the name a deploy file
uses (`artifact = "api-linux-amd64"`); a name is unique in a run, and the parser already
refuses two literal paths with the same file name. A declared path that matches no file,
names a directory, leads out of the checkout through a symlink, or repeats a name **fails
that step** although its command succeeded: the run fails there like any failing step
(later steps skipped, no artifact uploaded) and the digest says which artifact is missing,
because the code did not build what it promised. Only a passed run has artifacts.

**Upload.** After the whole run passed, and before the checkout is removed, syred hashes
each artifact and uploads it **over its hub link**, not over HTTP: machines the hub
attaches to over SSH or its local socket have no route to the hub's port and no machine
credential, so the link is the one path every machine has (`protocol/blob.go`):

| Message | Direction | Payload |
|---|---|---|
| `blob.put` | syred → hub | upload id, pipeline run id, digest, size |
| `blob.put.ready` | hub → syred | `have` (the hub has the blob: nothing is sent), or an error |
| chunk frame `0x11` | syred → hub | upload id, chunk number, at most 256 KiB |
| `blob.put.ack` | hub → syred | the chunk number written (syred keeps at most 8 in flight) |
| `blob.put.close` | syred → hub | chunks and bytes sent |
| `blob.put.done` | hub → syred | ok once the bytes matched the digest and the blob is in place, else the error |
| `blob.put.abort` | syred → hub | stops an upload |

The hub writes each chunk into the store as it arrives (a pipe into `Store.Put`, which
hashes as it writes) and accepts an upload only for a pipeline run running on that
machine, at most four at once per link. A link that ends aborts its uploads and nothing
partial is kept. None of these messages is spooled: a link that drops (the hub slept,
the network changed) fails the attempt, and syred waits for the next link and starts the
upload again, without limit while the run lasts; the run stays active on the machine
(listed in `worker.hello`), so the hub does not take it for lost. A hub that refuses an
upload is asked again with backoff (1 s doubling to 30 s), five times; then the run ends
in `error`. syred sends the passed `pipeline.result`, listing each artifact's step, name,
repo path, digest and size, only after the hub confirmed every upload.

**Recorded with the run's end.** The hub checks every listed blob is in the store and
records the artifacts in the same transaction that ends the run passed (the pipeline
store's `FinishRun` with `RunEnd.Artifacts`; artifact rows are the pipeline domain's), so a
passed run is never
seen without its artifacts; a result naming a blob the store lacks ends the run in
`error` ("run the pipeline again"). Table `artifacts`: id, run, project, repo, commit,
step, name, path, digest, size, created; unique (run, name); deleted with their run, repo
or project.

**Finding one.** `pipeline.Service.FindArtifact(repo, commit, name)` returns the artifact
of that name of the newest run of the repo at the commit that has one; `Artifacts` filters by
run, repo, commit, name or digest. The deploy domain builds a release from a repo's
latest passed run on its default branch and pins each service's artifact digest.

**REST.**

- `PUT /api/blobs/{digest}`: a **machine credential** only (`Authorization: Bearer
  smc_…`, as `/ws/worker` takes it; any request with `--no-auth`). The body is streamed
  into the store and checked against the digest: a mismatch is 400 and nothing is kept,
  more than the limit 413; 201 when stored, 200 when the hub had it. It is not syred's
  path (the link is); it serves tools and machines that reach the hub over HTTP.
- `GET` and `HEAD /api/blobs/{digest}`: a machine credential, or a person's session (the
  web app's downloads). Streamed with ranges, `ETag` and `Docker-Content-Digest` set to the
  digest; `?name=` makes it a download under that file name.
- A run's detail (`GET /api/pipeline-runs/{id}`, the run list, `fleet.update`) carries a
  passed run's `artifacts`.

**Retention** ([retention.md](retention.md)). Each repo keeps the artifacts of its last N
passed runs (`retention_artifact_runs`, 10) and any artifact whose blob something else
still needs: a domain adds a `blob.Referrer` to the composition root's `Pins` (the
deploy domain's live releases), whose digests are kept with the artifacts that name them. Other artifact rows
go. Then the blob domain's collector, the one path that deletes blobs, marks every digest
a Referrer names (the pipeline domain its artifacts' blobs; Pins the rest: live
releases, pending mirror bundles, the registry's images) and sweeps the others once they
are a day old and were not just kept (an upload whose result has not arrived yet, a
registry push naming a layer; [registry.md](registry.md#garbage-collection)). A Referrer
that fails stops the pass from deleting any artifact or blob.
Settings → Storage shows the blob store's size and the collector's last run.

## Images

A pipeline's `[[image]]` entries are container images the run builds ([The pipeline
file](#the-pipeline-file)): `name` (its repository under the project: lower-case letters
and digits with `.`, `_` or `-` between them), `containerfile` (a path in the repo),
`context` (the build context, a repo directory; the root by default), `target` (a stage)
and `args` (build arguments). They are the pipeline domain's like artifacts, and go into the
hub's own registry ([registry.md](registry.md#pipeline-pushes)): no external registry, no
HTTPS and no registry credential on any machine.

**Where.** A pipeline with images needs a machine with a container runtime: its requires
carry `container` (`protocol.PipelineRequires.Container`, `fleet.Requires.Container`), the
hub places it only on a machine whose facts list one (rootless Podman, then Podman, then
rootless Docker, then Docker: `internal/worker/container.Detect`, Linux only), and a
machine without one refuses the run ("a container runtime (Podman or Docker on Linux) to
build the pipeline's images").

**Building** (`internal/worker/pipeline/images.go`). Once every step passed, each image is
built as one more step of the run, named `image:<name>` (no step of the file can have that
name), on the host (never in the project's container), in the checkout, so a
Containerfile can `COPY` what the steps built:

```
<runtime> build -f <containerfile> -t localhost/syre-build/<name>:<run sid> [--target …] [--build-arg K=V …] <context>
  && <runtime> save [--format oci-archive] -o <run dir>/images/<name>.tar localhost/syre-build/<name>:<run sid>
<runtime> rmi localhost/syre-build/<name>:<run sid>      (whatever happened)
```

It is reported, timed out, redacted and digested like any step: **a failing build fails
the run with a digest** naming `image:<name>`, its exit and its output's end. The step's
check opens the saved archive (an oci-archive from Podman, a docker-archive from Docker:
`oci.OpenArchive`), copies the image into an OCI image layout beside the checkout
(`oci.Transfer`) and reads its platform from its config; an archive that holds no usable
image fails the step. The run's tag is per run (two runs of a repo may build at once) and
removed once saved; the runtime's layer cache stays for the next build.

**Pushing: over the link, not `/v2/`.** After the run passed and its artifacts are up,
every blob of each image (its config, its layers, then its manifest) is uploaded to the
hub's blob store **over the machine's link** with the artifacts' protocol (`blob.put`,
scoped to the running run; a blob the hub has is not sent again). The link is the one
path every machine has: the hub's own machine and SSH-attached machines may have no route
to the hub's HTTP port and hold no machine credential (F2's decision for artifacts), so
syred never calls `/v2/`. An upload that fails ends the run in `error`, as for artifacts.
The passed `pipeline.result` lists each image (`protocol.PipelineImage`: name, root
manifest digest, media type and size, platform).

**Recorded with the run's end.** The pipeline domain asks the registry (its consumer
interface `pipeline.Registry`, the hub's `registry.Service`) to record each image from the
blob store as repository `<project key>/<name>`, **tagged with the commit** (40 hex): every
blob linked to the repository and every manifest checked as a `PUT` over `/v2/` checks it
(`registry.Service.PushImage`). A blob missing from the store or a manifest the registry
refuses ends the run in `error` ("run the pipeline again"). Then, in the transaction that
ends the run passed, its images are recorded (table `pipeline_images`: run, repo, commit,
name, root digest and media type, total size, platform, reference
`<project key>/<name>:<commit>`, and every other digest it reaches), and
`pipeline.RunFinished` carries them. `pipeline.Service.FindImage(repo, commit, name)` finds
one (the newest run of the commit that built it), as `FindArtifact` finds an artifact.

**Surfaces.** A run's detail (`GET /api/pipeline-runs/{id}`, `fleet.update`) lists a
passed run's `images` (name, digest, size, platform, reference); the registry's view
(Projects and repos → Images) shows the repository and its commit tags, with the
`docker pull` command; `docker pull <hub>/<reference>` works from outside the fleet when
the hub has HTTPS ([registry.md](registry.md#who-may-pull-push-and-delete)).

**Retention.** Images are kept like artifacts: each repo keeps the images of its last N
passed runs (`retention_artifact_runs`), and any image a live release pins; the others'
rows go, and with each its **tag** in the registry (`Registry.UntagImage`, only while the
tag still names that image: a later run of the same commit may have moved it). The
registry forgets an untagged manifest a day later and the collector sweeps what nothing
names. The pipeline domain's `blob.Referrer` names every digest an image row reaches; the
deploy domain's names every digest a live release's images reach, so **a released image
survives the collector** even once its tag and its run are gone.

## The deploy file

```toml
# .syre/deploy.toml
[service.api]
kind = "binary"                      # binary | compose | image (static: not yet)
artifact = "api-linux-amd64"
run = "{bin} serve --port 8080"
secrets = "api"                      # name of a hub-held secret set, never values

[service.api.health]
http = "http://127.0.0.1:8080/healthz"
interval = "30s"
timeout = "3s"
start_grace = "20s"

[[service.api.log]]
match = "panic:|FATAL"

[service.shop]
kind = "compose"                     # a compose project of the images the pipeline builds
compose = "deploy/compose.yaml"      # the compose file, a path in the repo
images = { web = "shop-web" }        # compose service -> [[image]] name
secrets = "shop"
```

Machine names, environments and approval policy are not in this file. An agent with a
checkout can change how a service runs, which is reviewed like any code. It cannot change
where it runs or who approves it. Secret sets go from the hub to the target syred at apply
time only, written `0600`; they never appear in a packet, digest, checkout, log or MCP
payload.

Releases, environments and the deploys built from this file: [Deploys](#deploys). The
parser is `internal/deploy/spec`: unknown keys are refused, every problem is reported, a
key that would name a machine, an environment or approval says those live in the hub, a
binary service needs `artifact` and a `run` with `{bin}` (and no `compose`/`images`), a
compose service needs `compose` and at least one `images` entry (and no `artifact`/`run`),
and `static` is not deployable yet. A `kind = "image"` service names one image (a pipeline
image, or an external one pinned by digest) and nothing a machine runs: only a gitops
environment deploys it, by writing its digest into manifests ([gitops.md](gitops.md)).

## Deploys

A release of a project goes to its environments one after the other: by itself to the
first (staging), then, once it succeeded there, to the next, where production waits for a
person's approval. The hub decides what to deploy where; the target machine's syred
applies it, gates it on its health checks and rolls back by itself when the gate fails
(decision 3: syred applies, agents author).

**Two deployers.** An environment's deploys are applied by its target machines' syred
(below and [the applier](#the-applier)), or, for a `gitops` environment, by a commit the
hub makes to a manifests repo that Argo CD or Flux applies ([gitops.md](gitops.md)). Both
sit behind one seam, `deploy.Applier` (the targets a deploy is queued with, the releases
it refuses, how a queued deploy starts); approval, promotion, superseding and rollback
are the same for both.

**One domain.** Environments, their targets and secret sets, releases and deploys are one
domain, `internal/deploy` (its store `deploysql` with its own schema file, its REST
handler `deployhttp`, its file `deploy/spec`; syred's applier is `internal/worker/deploy`).
Asked whether Syre Cloud would split them: no. A deploy is the join of a release and an
environment, and approving it, superseding a waiting one, choosing the targets and
decrypting the secret set are one transaction's worth of the same state; split, every
deploy would be a cross-service saga. A Cloud "deploys" service holds all of it, as the
domain does.

**Environments** (Settings → Environments, REST under `/api/projects/{id}/environments`
and `/api/environments/{id}`). A project's environments have a name, a kind (`staging` or
`production`), whether a deploy there waits for approval (production yes, staging no, both
changeable) and a position (promotion order). Their **targets** are machines; every
target must allow `deploy` work (its policy), and **a production environment takes only
machines with the `serving` role**: adding any other is refused with a message saying a
machine that runs agent sessions or pipeline runs must not run production (decision 12),
and an environment with such a target cannot be made production. A staging environment
takes a dedicated machine. Their **secret sets** are named sets of key/value pairs (keys
are environment variable names); the values are sealed with the hub's secret key, bound to
the set (`secrets.SecretSet`), and **write-only**: the API, the web app and fleet updates
show a set's name and keys, and an edit sets or removes keys without showing the others.

**The deploy file is read at the commit.** The hub has no copy of a repo in general, and
a release must pin the file of the commit that was built, not whatever a checkout has
later. So the machine that runs a pipeline at a commit reads `.syre/deploy.toml` from that
commit (`git show <sha>:.syre/deploy.toml`, never the working tree) and sends it, unparsed,
with `pipeline.result` (`PipelineResult.DeployFile`, at most 64 KiB); the pipeline domain
carries it on `pipeline.RunFinished`. A repo whose pipeline the hub stores (it cannot carry
`.syre/`) has no deploy file.

**Releases.** When a run on a repo's default branch ends passed or failed, the domain
records it as the repo's **head** in the project (`deploy_heads`; a canceled, errored or
skipped run says nothing about the code and changes nothing; an older run arriving late
is ignored). Then, when every repo bound to the project whose head carries a deploy file
has a head that passed, it builds a **release**: each service of each deploy file pinned
to the head's commit, the pipeline run that passed it and its artifact's digest and size
(found with the pipeline domain's `FindArtifact`), with the file's content (run, health,
log matchers, the secret set's name) pinned as `deploy.apply` will send it. A deploy never
reads a repo or a deploy file again. A release with the same content is not built twice.
A head that cannot be released records why (`Head.Problem`: the file does not parse, an
artifact it names was not built by a passed run of that commit, two repos declare the same
service), and `inspect kind=deploy` shows it. **Live releases keep their blobs**: each
project's latest release, each environment's current and previous release and those of
deploys that have not ended are a `blob.Referrer`, so retention keeps their artifacts and
the blob sweep keeps their blobs.

**Deploys.** A deploy is a release applied to an environment, on each of its targets.

| State | Meaning |
|---|---|
| `awaiting_approval` | the environment requires approval: a card in Decisions waits for a person |
| `queued` | its targets are waiting to be placed (the machine is offline, busy, or held) |
| `applying` | a target got `deploy.apply` and is fetching and starting the release |
| `health_check` | every started target is gating on the services' health |
| `succeeded` | every target runs the release; it is the environment's current release |
| `failed` | a target could not apply it (an artifact, a service that would not start); every target is back on its previous release |
| `rolled_back` | a health gate failed; every target is back on its previous release |
| `canceled` | denied, or superseded by a newer release while it waited |

- A new release is asked for in the project's first environment (`TriggerRelease`); a
  deploy that succeeded (and was not a rollback) is asked for in the next environment
  (`TriggerPromote`). Each is keyed by what caused it, so a redelivered event asks once.
- Asking for a deploy supersedes the environment's deploys still waiting (for approval or
  a machine) for an older release. One deploy applies in an environment at a time.
- **Approval** is a person's REST call (`POST /api/deploys/{id}/approve` or `/deny`, from
  a session or device): MCP credentials never reach the REST API, and no MCP tool approves.
  The Orchestrator's `manage_work action=promote` (id: the environment) asks for the
  previous environment's release there and `action=rollback` for the release the
  environment ran before; both answer that a deploy that waits is a person's to approve. A
  person can ask for the same from Settings → Environments' REST routes. Health-gate
  rollbacks need no approval: the target does them by itself.
- **The approval card** (Decisions, desktop and phone) shows the release and what it
  replaces, each repo's commit range since the environment's current release with the
  pipeline run that passed it, the services that change, and who asked.
- **Placement.** Each target is placed by the scheduler through `fleet.Dispatcher` as work
  of class `deploy` on that machine (`Requires.Machine`), so the placement gate's policy,
  holds and admission apply; a target holds a slot while it applies. The hub records the
  environment's current release as the deploy's previous release when its first target
  starts.

**The protocol** (`internal/protocol/deploy.go`; the target's side is
[the applier](#the-applier)):

| Message | Direction | Payload |
|---|---|---|
| `deploy.apply` | hub → syred | deploy id/sid, project, environment, release id/sid, `release_dir` (the release's sid), every service (name, kind, repo, commit; a binary's artifact name/digest/size and `run` with `{bin}`; a compose service's pinned compose file and images (`protocol.DeployImage`); health check, log matchers, secret set name and its values), the previous release (`previous`, nil for none) |
| `deploy.status` | syred → hub, spooled (task event) | deploy id, state `applying` or `health_check`, a note |
| `deploy.result` | syred → hub, spooled (final status) | deploy id, state `succeeded`, `failed` or `rolled_back`, the health verdict (`passed`, `failed`, `none`), whether it rolled back, error, each service's outcome, the failing service's log tail (redacted, at most 4 KiB) |
| `deploy.rollback` | hub → syred | deploy id: return to the release that machine ran before it; answered by a `deploy.result` of state `rolled_back` |
| `deploy.credential` / `deploy.credential.result` | syred → hub / hub → syred, not spooled | a credential to pull an external image the deploy's release pins; answered only for a deploy applying on that machine, with a pull-only token (or ECR's minted password) and its expiry ([registry.md](registry.md#external-registries)) |

When one target of a deploy fails, the hub asks the targets that succeeded to roll back
and ends the deploy once they answered. A target its machine lost (syred restarted
mid-apply and does not list the deploy in `worker.hello`'s `active["deploy"]`) fails.

**Artifacts are fetched over the link**, like uploads (machines the hub attaches to have
no route to its HTTP port): `blob.get` (download id, scope = the deploy's id, digest) →
`blob.get.ready` (size, or why not) → binary data frames `0x12` (`[id 36][seq u64][≤256
KiB]`, each acked with `blob.get.ack`, at most 8 unacked) → `blob.get.done` (frames and
bytes sent). The hub serves a blob only to a machine applying a deploy whose release (or
previous release) pins it. syred's `blob.Downloader` writes to a temporary file and names
it only once the bytes match the digest.

**Secrets reach the target only.** The hub decrypts a service's secret set when it sends
`deploy.apply`, for that apply only; the values are nowhere else (not in a release, a
deploy, a view, a fleet update, a packet, a digest, `inspect`, pulse or a log).
`protocol.SecretValues` prints its keys, never its values, wherever it is formatted or
logged. The hub also replaces any of the set's values in what a machine reports (a status
note, an error, a log tail) with `[redacted]` before storing it. A test drives the whole
loop and looks for the values in all of those.

**The Orchestrator's surface.** `inspect kind=deploy` with a project shows each
environment (kind, approval, targets, the release it runs), the repo heads with any
problem, and the recent deploys; with a deploy's sid it shows where and why, each
target's state and health, the commit range, the services that change, the error and the
log tail's end; with a release's sid its repos and services. Pulse triggers:
`deploy_awaiting_approval` and `deploy_rolled_back` (also for a deploy that failed).

| REST route (a person's) | |
|---|---|
| `GET/POST /api/projects/{id}/environments` | list (targets with role, secret set names and keys, current release, last deploy), add |
| `PATCH/DELETE /api/environments/{id}` | change, delete (refused while a deploy applies) |
| `POST /api/environments/{id}/targets`, `DELETE …/targets/{machine}` | add a target (refusals say why), remove one |
| `PUT/DELETE /api/environments/{id}/secret-sets/{name}` | set or remove keys (`{values, remove}`), delete a set |
| `POST /api/environments/{id}/promote`, `…/rollback` (`?project=` for a name) | ask for a deploy |
| `GET /api/projects/{id}/releases`, `GET /api/releases/{id}` | releases |
| `GET /api/deploys?project=&environment=&state=`, `GET /api/deploys/{id}` | deploys with their approval card's data |
| `POST /api/deploys/{id}/approve`, `…/deny` | decide a deploy awaiting approval |

Left for later: a deploy file stored in the hub for a repo that cannot carry one; static
services (refused by the parser). Old releases and deploys go by
[retention](#retention-of-releases-deploys-and-incidents).

## The applier

The target's syred applies a deploy (`internal/worker/deploy`, registered with the
daemon's handler registry like every domain's syred side). It is the only code that
touches a deploy target (decision 3): deterministic, with no agent and no prompt. It
follows the self-update's swap, confirm and roll back (`internal/selfupdate`), except that
what it swaps is a link, so the release before is still on disk and a rollback is a
switch and a restart.

**Linux only**: a service runs as a **systemd user unit** (a compose service's unit runs
its compose project: [Compose services](#compose-services)),
and every other OS refuses a deploy with a message that says so (the package builds
everywhere). It needs a systemd user manager for syred's user, and **lingering** on for
that user, so the services run without a login and start at boot. syred checks both before
each apply; when lingering is off it runs `loginctl enable-linger` (allowed for a user on
most distributions), and when that is refused the deploy fails with what to run once on
the machine: `sudo loginctl enable-linger <user>`. syred never uses sudo. A syred started
outside a login session finds the user manager through `/run/user/<uid>` when
`$XDG_RUNTIME_DIR` is unset.

**Where things are** on the target (`<state>` is syred's state directory, `~/.syre` by
default):

```
<state>/deploys/<project>/<environment>/
    state.json                      what runs, the operation in progress, the last 20 deploys
    current -> releases/<release>   the release the units run
    releases/<release>/             the release's sid
        release.json                its services as deploy.apply sent them, no secret values
        <service>/<artifact>        the binary (0755), fetched by digest over the link
        <service>/compose.yaml      a compose service's compose file, as the release pinned it
        <service>/secrets.env       its secret set (0600), when it reads one
~/.config/systemd/user/syre-deploy-<project>.<environment>.<service>.service
```

`<project>` is the project's name when it is lower-case letters, digits, `-` and `_`,
else a cleaned form with a short hash. The environment directory is `0700`; the
secrets file is created `0600` and holds `KEY='value'` lines for the unit's
`EnvironmentFile`. The unit runs `/bin/sh -c "exec <run>"` with `{bin}` replaced by
`current/<service>/<artifact>`, so switching the link switches every service at once; its
working directory is `current/<service>`; it sets `SYRE_RELEASE` and `SYRE_SERVICE`;
`Restart=on-failure`; `WantedBy=default.target`; **`Slice=syre-deploys.slice`**, never
the worker slice that holds agent sessions ([guardrails.md](guardrails.md#deployed-services));
and **`OOMScoreAdjust`** below every agent session's +300, so when memory runs out the
kernel kills an agent long before a deployed service. It asks for -100, but a user
manager cannot give a unit less than its own score (an unprivileged process may not
lower it, and systemd then runs the unit at the manager's score), so syred writes the
lowest the manager grants: its own score (`user@<uid>.service`'s, read once; 0, or 100
on systemd 250 and later), at least -100. Measured on systemd 259: a unit asking for
-100, 0 or 50 runs at 100, one asking for 200 at 200.
Its output goes to the user journal (`journalctl --user -u <unit>`). An environment keeps
three release directories (the current, the previous and the newest other); older ones go
with their secrets file.

**Applying** (`deploy.apply`). syred admits it like any new work (directives and the
machine policy, class `deploy`), checks the payload (plain names, binary services with `{bin}`
in `run`, compose services with local image names and digests, variable-name secret keys)
and then, one operation per environment at a time (what differs for a compose service:
[Compose services](#compose-services)):

1. finishes an operation a stopped syred left in the environment (below);
2. answers at once when the release already runs here, passed its gate here and every
   unit is active: a re-apply is a no-op success;
3. checks the user manager and lingering;
4. records the operation (`applying`, "fetching") in `state.json`, reports `applying`,
   lays the release out: each artifact fetched over the link (`blob.get`, scoped to the
   deploy; a file already there with the digest is kept), made executable; each secrets
   file written; the manifest last;
5. records "switching" and switches: units of services the release no longer has are
   stopped, disabled and removed; its units are written; the current link is replaced
   (a new link renamed over it, atomic); `systemctl --user daemon-reload`; each unit is
   enabled and restarted;
6. records "gating", reports `health_check` and runs the **health gate**;
7. records the outcome, sends `deploy.result`, ends the operation, and prunes old
   releases.

A fetch that fails changes nothing (`failed`). A start that fails (systemd refuses a unit)
switches back to the release before (`failed`, rolled back).

**The health gate.** Each service waits its `start_grace` from the switch (a service with
no health check waits the deploy file's default, 20 s). A service with no health check
passes if its unit is then active. A service with one is probed: an HTTP GET of
`health.http` within `timeout`, at the end of the grace and then every `interval`, at most
three times; it passes at the first 2xx answer while its unit is active, and fails after
three probes that did not pass, or at once when its unit is not active (it exited, or
systemd is restarting it after a crash). So a service has at most
`start_grace + 2 × interval + timeout` to become healthy (20 s + 60 s + 3 s with the
defaults). The verdict is `passed` when every service passed and any declares a check,
`none` when none does, `failed` otherwise. Log matchers are not part of the gate; they
are [checks](#checks-and-incidents), which start once the gate is over.

**When the gate fails** syred switches back to the release before and restarts it, with
no one asked (decision 8), and reports `rolled_back` with the failing service's error
and **log tail**: its last 30 journal lines since the switch, with every secret value of
the apply and anything that looks like a credential replaced (`internal/worker/redact`),
at most 4 KiB. The rollback itself is not gated. A first release on the machine (nothing
ran before) is stopped instead: its units are disabled and removed and the deploy is
`failed`.

**Rolling back** (`deploy.rollback`, when another target of the deploy failed). syred
finds the deploy in its records and switches to the release that ran before it, or stops
the services when none did, and answers `rolled_back`. It is idempotent: an environment
already back answers `rolled_back` again without restarting anything (the hub asks on
every relink until it has the answer). A machine that runs a third release by then, or
has no record of the deploy, answers `failed` and changes nothing.

**A stopped syred.** Each step that changes what runs is written to `state.json`
(atomically) before it is taken, with the release that ran before. When syred starts it
lists the deploys left in progress as active in `worker.hello` (so the hub waits for
them instead of taking them for lost) and finishes them: an apply stopped while
fetching changed nothing and is reported `failed`; one stopped while switching or gating
puts the release before back and is reported `failed`; a rollback is done again; an
outcome that was decided but maybe not sent is sent again (the hub takes a result once).
When that cannot be done at start (no user manager yet), the next apply or rollback of the
environment does it first. A self-update of syred leaves the services running: they are
the user manager's, not syred's children.

**Uninstalling syred stops what it deployed.** Once syred is gone nothing would apply,
gate, check or roll back those services, so `syred uninstall` (and the removal the hub
runs when a machine is removed) never leaves them running silently: when the last syred
identity on the account goes, every unit an environment's `state.json` names is
stopped, disabled and its file removed, the user manager reloads, and
`<state>/deploys` (the releases and their secrets files) is deleted; the output lists
each service it stopped (`wdeploy.Decommission`). A unit that will not stop keeps its
release on disk and the uninstall reports the error. `--keep-deploys` leaves them
running, and the output says they are now managed by nothing. While another identity
remains on the account (a shared home), they are kept for it, and the output says so.
Only units syred's state names are touched, never another `syre-deploy-*` unit.

**Secrets** are written at apply time to the release's secrets file only: never to
`release.json`, `state.json`, a unit file, a log line, a status note, an error or a log
tail (the applier's tests look for the values in all of them).

## Compose services

A deploy file's `kind = "compose"` service runs a compose project of images the pipeline
built, pinned by digest:

```toml
[service.shop]
kind = "compose"
compose = "deploy/compose.yaml"      # the compose file, a path in the repo
images = { web = "shop-web", worker = "shop-worker" }   # compose service -> [[image]]
secrets = "shop"                     # optional, as for a binary service

[service.shop.health]                # optional, as for a binary service
http = "http://127.0.0.1:8081/healthz"

[[service.shop.log]]
match = "panic:"
```

**Pinned in the release.** The machine that runs a pipeline at a commit reads the compose
files its deploy file names from the commit itself (`git show`, like the deploy file) and
sends them with `pipeline.result` (`ComposeFiles`, at most 16 of 64 KiB); the pipeline
domain carries them on `RunFinished`, and the deploy domain keeps them with the repo's head.
A release pins each compose service: every image it maps, found with `FindImage` at the
head's commit, and the compose file **as it will run**, each mapped service's `image:`
replaced (comments and the rest kept, `go.yaml.in/yaml/v3`) by the image's local name and
digest, `localhost/<project key>/<image>@sha256:…`. `localhost/` is never a registry a
runtime would pull from instead of what the target loaded. A compose file that is missing
at the commit, does not parse, lacks a mapped service, or an image no passed run of the
commit built, keeps the head from being released, and the head says why
(`inspect kind=deploy`). The release's service carries the compose text and each image
(`protocol.DeployImage`: compose service, image name, local name, registry reference, root
digest, media type, size, every other digest, platform); `DeployService.Digests()` is what
the target may fetch for its deploy and what live releases keep from the collector;
`DeployService.Pin()` (the compose file's digest) is what the approval card's "services
that change" compares. Services the file does not map run the image they name, pulled by
the runtime as compose does. `images` may also map a compose service to an **external
image pinned by digest** (`db = "ghcr.io/acme/db@sha256:…"`): the target pulls that one
from its registry with Syre's client and a pull-only credential it asks the hub for
(`deploy.credential`), loads it under `localhost/<registry>/<repository>` and runs it by
a tag naming its digest ([registry.md](registry.md#external-registries)).

**On the target** (`internal/worker/deploy/compose.go`), the applier treats a compose
service like a binary one (release directories, the current link, `state.json`, the
health gate, rollbacks, crash recovery), with these differences:

- **The runtime**: the machine's preferred runtime and the compose command that drives
  it, found once (`DetectContainers`): for Podman `podman-compose` when it is on PATH,
  else `podman compose` when Podman finds a provider; for Docker `docker compose`, else
  `docker-compose`. Never the other runtime's compose (it would not see the loaded
  images). A machine with none fails the deploy saying what is missing.
- **Images**: before the switch, each pinned image the runtime does not hold by digest
  (`<runtime> image inspect <local name>@<digest>`) is fetched **over the link** like an
  artifact (`blob.get` scoped to the deploy: the manifest, then each blob it names, each
  checked against its digest, straight into an OCI layout), checked against the machine's
  architecture, written as an oci-archive tagged `<local name>:<release>` and loaded
  (`podman load` / `docker load`); the runtime must then find it by its digest (Docker's
  classic image store drops a loaded image's digest: use Podman or Docker's containerd
  image store, which the error says). An image it holds already is only tagged with the
  release. A pruned release's tags are removed (an image no tag and no container uses
  leaves the runtime). No registry, no HTTPS, no credential: Docker's HTTPS requirement
  does not apply inside the fleet.
- **The release directory** holds `<service>/compose.yaml` (the pinned file, 0600) and
  `<service>/secrets.env`.
- **The unit** (`syre-deploy-<project>.<environment>.<service>.service`, in
  `syre-deploys.slice`, `OOMScoreAdjust` as for every deployed unit) runs the project **in
  the foreground**: `ExecStart=<compose> -p syre-<project>-<environment>-<service> -f
  current/<service>/compose.yaml up --no-build --remove-orphans`, `ExecStop=… down`,
  `Restart=on-failure`. So the unit is active while the project runs, its containers'
  output is the unit's journal (the gate's log tail and the log checks read it, unchanged),
  and stopping the unit takes the project down. Its secret set is the compose command's
  environment (`EnvironmentFile`): the compose file uses it as `${VAR}` or in `environment:`.
  `PATH` names the runtime's directory (podman-compose runs `podman`).
- **The switch** first stops the units of the compose services that run (their `down`
  reads the compose file that started them), then moves the current link and starts the
  new units; a rollback does the same the other way.

Checks are those of a binary service: the health probe, the unit's state (`active` while
the project runs: a project whose containers all stopped ends its `up`), and log matchers
over the unit's journal, which holds the containers' output. `podman logs` / `docker
compose -p <project> logs` show the same by hand. Guardrails: the compose command is in the
deploy slice; the containers run under the runtime (Podman's per-container scopes, or
`dockerd`), never in a session scope, so they are never shed and count as other load in
admission ([guardrails.md](guardrails.md#deployed-services)). Named volumes persist across
releases; a relative bind mount (`./data:/data`) resolves in the release directory and
does not (use a named volume). Uninstalling syred stops each unit, which takes its project
down; images stay in the runtime.

## Checks and incidents

Once a release runs, its target keeps checking it, and a failure becomes an
**incident**: deduplicated, rolled back when it follows a deploy closely, and filed as
one bug issue that Autopilot can fix. Two domains do it: the **check** side on syred
(`internal/worker/check`) and the **incident** domain on the hub (`internal/incident`,
its store `incidentsql` with its own schema file, its REST handler `incidenthttp`;
`internal/incident/signature` is the log-line normalization both sides share). The
controller keeps only `inspect kind=incident` and the pulse text
(`controller/incident_surface.go`).

**Checks** (syred). For every service the applier runs (it reads them from the
environments' `state.json` and `release.json`, `wdeploy.Deployed`), syred runs three
kinds of check locally:

| Kind | What | How often |
|---|---|---|
| `health` | a GET of the deploy file's `health.http` within `timeout` answers 2xx | every `health.interval`, judged only while the unit is active (a unit that is down is the unit check's failure, so one crash is one incident) |
| `unit` | `systemctl --user is-active` says `active` | every interval (the health interval, else the deploy file's default, 30 s) |
| `log` | a line the service printed matches one of its `[[service.*.log]]` matchers; each matching line's **signature** is a check of its own | the journal is read by cursor (`journalctl --user _SYSTEMD_USER_UNIT=<unit> -o json`, the service's own output only, never systemd's lines about it) every 5 s or interval, whichever is shorter |

Checks start once an apply's health gate is over (an environment with an operation in
progress is left alone: the gate judges a release being applied), follow the `current`
release (a rollback included; the journal is read from the moment that release was
switched to, so what another release printed is never blamed on it), and stop when a
service or an environment goes. Their state is kept beside the environment's
(`checks.json`: what each check last reported, the journal cursors), so a restarted
syred neither loses a failing check nor reports it twice. An apply or a rollback that
ends kicks a look at once.

**State changes only, debounced.** syred sends `check.state` (spooled, so a failure seen
while the hub sleeps arrives when it wakes) only when a check's state changes:

- a health or unit check reports a new state once it saw it on **2 observations in a
  row** (one bad probe, or a restart in flight, is not an incident);
- a log check fails at the **first** matching line (a panic is not a blip) and is ok
  again once its signature has not matched for a whole interval;
- a check that changed state **4 times within 10 intervals is flapping**: its next
  failure says so, and it is ok again only after **10** good observations in a row (for
  a log signature, 10 quiet intervals);
- a service tracks at most 20 log signatures at once; a new one beyond that is only
  logged on the machine.

`check.state` (`internal/protocol/check.go`, syred → hub): project, environment and
service; the release it runs; the kind (`health`, `unit`, `log`); the state (`ok`,
`failing`); a log check's signature; the detail (the probe's answer, the unit's state,
the matching line); on a failure the unit's last 30 journal lines; the check's interval;
whether it is flapping; when it was observed. Every line that leaves the machine has
the service's secret values (read from its secrets file) and anything that looks like a
credential replaced (`internal/worker/redact`); the signature is computed from the
redacted line.

**Signatures** (`internal/incident/signature`). A log line is normalized so the same
failure printed again, at another time, for another request, is one signature: ANSI
escapes and control characters go; timestamps (ISO 8601, Go's log format, syslog, a time
of day) become `<ts>`; UUIDs `<uuid>`; IPv4 addresses (with a port) `<ip>`; in a path,
each segment holding a digit becomes `*` (`/srv/releases/rl8x9k2/api` and
`/tmp/go-build123/b001` vary there); `0x…` numbers and words of 8 or more hex digits
with a digit `<hex>`; other words of 6 or more letters, digits, `_` and `-` mixing
letters and digits `<id>`; every other number `<n>`; white space collapses; at most 200
bytes. `panic: runtime error: index out of range [5] with length 3` becomes
`panic: runtime error: index out of range [<n>] with length <n>`. It is idempotent, so
the hub normalizes what a machine sent again.

**Alerts** are incidents too: the alert domain polls Alertmanager, Datadog and Grafana and
reports an alert mapped to a service as a check of kind `alert` whose signature is its
labels, through the same path (`incident.Service.ReportAlert`; [alerts.md](alerts.md)).
No machine may report that kind.

**Incidents** (hub). An incident is keyed by its **fingerprint**: the project, the
environment, the service, the check's kind and its signature (`""` for health and unit
checks). Table `incidents` (state `open` or `resolved`, a count, how many times it
opened, the latest detail and log tail, the release, its issue, what it rolled back, a
decision waiting for a person), with `incident_machines` (each machine's last report),
`incident_timeline` (what happened, its latest 200 entries) and `incident_fixes` (the
merges that delivered its issue), in `internal/incident/incidentsql/schema.sql`.

- A failing report with no incident opens one (`incident.IncidentOpened`, in the
  transaction that records it).
- A failing report of an **open** incident, from that machine or another target, is a
  repeat: its count goes up, its last seen and detail are updated, and **nothing else
  happens** (no issue, no event).
- A failing report of a **resolved** incident reopens it (`IncidentOpened`, reopened).
- An ok report counts toward resolving: once every machine that reported it failing
  reports it ok, it is green from then; it **resolves after its check stayed green for
  N intervals** (`resolve_after`, 3 by default; the hub looks every 5 s), with
  `incident.IncidentResolved`. Its issue gets a note and is **never closed by Syre**.
  A person may also resolve one by hand (`POST /api/incidents/{id}/resolve`).
- **A service that goes resolves its incidents.** When a deploy succeeds with a release
  that no longer has a service (removed from the deploy file, or a rollback to a release
  without it), the service's open incidents in that environment resolve: their checks
  stopped with the service and would never turn green. The timeline says `service
  removed`, and the issue's note says which release and deploy dropped it (the domain's
  subscriber to `deploy.DeployFinished`).
- The hub scrubs the environment's secret values from every report before it stores it
  (`deploy.Service.Redactor`, as for deploy reports).

**The response** to an opening (the domain's own subscriber to `IncidentOpened`,
idempotent per opening: the rollback is keyed by it, the issue by a marker line in its
body), in this order:

1. **Rollback first, in the watch window.** When the environment's latest deploy that
   succeeded brought the release that fails and ended at most the **watch window**
   (`watch_window_minutes`, 10 by default, hub-wide) before the incident opened, that
   deploy is rolled back: the deploy domain's `RollbackDeploy` asks for a deploy of the
   release the environment ran before it, **with no approval** even in production (as a
   failed health gate's rollback), keyed by the incident's opening, and cancels the
   promotions of the bad release from there that have not started (a release rolled back
   is not promoted). A deploy still applying in the environment, a rollback deploy (a
   rollback is never rolled back: two bad releases would bounce), or a deploy with
   nothing before it is not rolled back; the timeline says why.
2. **Then the issue.** A new incident files one **bug issue** through `IssueFiler`
   (adapted to the hub's issues in the composition root): kind bug, label `incident`,
   priority P1, ready for Autopilot, the service's repo bound (from the release), and a
   body with the check, the signature, the release, the rollback, the **redacted log
   tail** and the environment's **recent deploys with their commits**. A project holds at
   most `max_open_issues` (5 by default) open incident issues: beyond that the incident
   is recorded without one (decision `capped`), the pulse says so, and a person may file
   it (`POST /api/incidents/{id}/file`).
3. **A reopened incident** with an issue: when the release it reopened on **claims to fix
   it** (it pins the commit that delivered the issue, or was built after that merge
   landed: releases are built from each repo's latest default-branch run), the **loop
   guard** holds the issue instead of sending it back to Autopilot: an issue hold (shown
   in Decisions, with what happened; Autopilot dispatches no held issue), the issue back
   in the queue so releasing the hold is all a person does to let Autopilot try again,
   a note on the issue, decision `loop_guard`. Otherwise an issue still open gets a note;
   a done issue whose fix landed but is not in the release yet gets a note (another fix
   would fix it twice); a done issue with no fix goes back to the queue (Autopilot takes
   it again); a canceled one gets a note and stays canceled. The fix is recorded when a
   merge delivers the issue (`events.MergeLanded` carries the issue; branches under
   `syre/` are stacked work and fix nothing that deploys).

The response publishes `incident.IncidentResponded` (what was rolled back, what happened
to the issue), which the pulse reports.

**The Orchestrator's surface.** Pulse triggers `incident_opened`
(`incident: api health in staging (nc7qk3m); rolled back dp8k2m3; filed I7QK3M`, or
`…; not filed: the project is at its cap of open incident issues`, or `… reopened; …;
its release has the fix: I7QK3M held, a person decides`) and `incident_resolved`.
`inspect kind=incident` with a project lists its open incidents one line each; with an
incident's sid it shows what fails, the counts, the issue, the latest timeline and the
log tail's end (both within the 250-token digest budget).

| REST route (a person's) | |
|---|---|
| `GET /api/incidents?project=&environment=&state=&limit=` | incidents, newest opened first (with the project's name) |
| `GET /api/incidents/{id}` | one incident with its machines, timeline and fixes |
| `POST /api/incidents/{id}/file` | file its issue now, whatever the cap |
| `POST /api/incidents/{id}/resolve` | resolve it by hand |

Browsers get `fleet.update` of kind `incident` on every change.

**Configuration** (`hub.toml`):

```toml
[incidents]
watch_window_minutes = 10   # -1: an incident never rolls a deploy back
resolve_after = 3           # intervals the check stays green before an incident resolves
max_open_issues = 5         # per project; beyond it incidents wait for a person
```

## External CI and the release gate

A repo whose team keeps its CI elsewhere (GitHub Actions, GitLab CI, Bitbucket
Pipelines, Jenkins reporting statuses) can make that CI gate its releases. Each repo of a
project has a **release gate** (deploy domain, table `release_gates`): with
`external_checks` on, a head is released only once **its commit's external checks
passed** too.

**Alongside, not instead of, Syre's own pipeline run.** A release pins what Syre's run
built and read at the commit: the artifacts and images (in the hub's blob store and
registry) and the deploy file. External CI builds none of that, so a gated head still needs
its passed run; the gate adds the external verdict on top. A repo whose tests live only in
external CI keeps a `.syre/pipeline.toml` with just its `release = true` build steps.

- **When.** Building a release (after a run ends, or when a gate changes), each gated
  head's commit is asked of the repo's forge through `deploy.ExternalChecks` (the
  composition root's `forgeChecks`, over `forge.Client.CommitChecks`,
  [forges.md](forges.md#external-ci-commitchecks)). Passed: the head may go (its release's
  repo records `external: passed`, which is not part of the release's content, so turning
  the gate on or off never rebuilds the same release). Anything else holds the release
  and the head says why (`Head.Problem`, also in `inspect kind=deploy`):
  - `none`: "waiting for external CI to report on 1a2b3c4d5e6f" (no CI reported yet);
  - `pending`: "waiting for external checks on …: 1 of 3 checks running: test";
  - `failed`: "external checks failed on …: failed: test (ubuntu-latest)", with the failed
    job's digest (GitHub Actions, GitLab CI; within 250 tokens) on the head;
  - `unknown`: "cannot read the external checks of …: …" (a hosted repo, no forge, no
    credential, an error).
- **Asked again.** Every minute the domain asks again for every held head
  (`Service.WatchExternal`, `RecheckExternal`), failed ones included (a re-run that passes
  releases the head), and builds the release when they pass. Polling only: no forge calls
  the hub. A newer run's head replaces a held one.
- **Head state** is kept with the head (`deploy_heads.external*`) and sent to browsers
  (`fleet.update` kind `deploy_head`).
- **REST** (a person's): `GET /api/projects/{id}/release-gates` (the gates, and every
  head with its external state and problem), `PUT /api/projects/{id}/repos/{repo}/release-gate
  {external_checks}`; a commit's checks for any run or release:
  `GET /api/projects/{id}/repos/{repo}/commits/{sha}/checks`. No MCP surface (the schema
  budget; a gate is a person's setting).

## Retention of releases, deploys and incidents

Each compaction pass (Settings → Storage, [retention.md](retention.md)) runs the deploy
and incident domains' steps after the pipeline's. What is live is never deleted:

- **Releases** (`deploy.DefaultRetention`): each project's latest release, each
  environment's current and previous release, and the releases of deploys that have not
  ended (and what they return to) are kept; so are each project's **last 20**. Older
  releases go with their deploys. Their artifacts' blobs are then unpinned and go by the
  pipeline's retention.
- **Deploys**: every deploy that has not ended, each environment's latest success and the
  latest success of the release before it (what makes "current" and "previous"), and each
  environment's **last 50** are kept; older ones go with their targets.
- **Decisions on deploys** ([Decision timing](#decision-timing)) are not deleted with
  their deploys: they are the record the timing is read from (a few rows a week), and go
  with their project.
- **Incidents** (`incident.DefaultRetention`): every open incident, and each project's
  **last 50 resolved** ones (by when they resolved), with their timelines, are kept;
  older resolved ones go. A failure that comes back after its incident went opens a new
  one and files a new issue.

The counts are fixed in code (no setting): the rows are small, and "what runs and what ran
just before" is what a person or the Orchestrator looks at.

## The Ship view

The web app's **Ship** view (`/ship`, key 3, between Plan and Fleet; on the phone
`/inbox/ship` from the inbox's More) shows, for each project with environments
(`web/src/features/ship`, with the incident models in `features/incident`):

- the **decision timing** line at the top ([Decision timing](#decision-timing)): "Last 30
  days · Review: 12 decisions, median 4m, 83% approved without changes · Deploy
  approvals: 5, median 2m, 100% approved";
- each **environment** in promotion order: kind, whether it waits for approval, its
  target machines, and the **current release** with its services (repo, commit, artifact
  name and short digest) and repos' commits;
- **deploys awaiting approval**, each opening its approval card in Decisions (approving
  stays there);
- **open incidents**: the check, count, last seen, the detail, what it rolled back, its
  issue (a link to it in Plan), and a **File issue** button for one the project's cap
  left unfiled;
- **recent deploys**: release → environment, state, trigger, who asked and approved, when.

It reads the REST routes of the deploy and incident domains (`GET
/api/projects/{id}/environments`, `/api/releases/{id}`, `/api/deploys`, `/api/incidents`)
and the two decision summaries, and stays live from `fleet.update` kinds `deploy`,
`environment` and `incident`. Incident, environment and release sids (`nc…`, `en…`,
`rl…`) open it. No charts.

## Decision timing

Through M1 a person approves every Review and every production deploy (decision 10).
Whether to add an autonomy policy later (starting with incident fixes that pass cross
review) is decided on data, so each decision is recorded when it is made:

- **Review** (the hub's review code, table `review_decisions` in the base schema,
  `store.ReviewDecision`): the task, its issue and project, the decision (`approved` or
  `changes_requested`), who decided, when the work became **available** (the session's
  last turn end or completion, or an earlier decision on that task, whichever is later)
  and when it was **decided**, and its **round** on the work: 1 for the first decision on
  the issue (or on the task, for work without one; a follow-up session that carries
  requested changes counts as the same work), 2 after one change request, and so on.
- **Deploy approvals** (the deploy domain, table `deploy_decisions`, `deploy.Decision`):
  the deploy, project, environment and its kind, the verdict (`approved` or `denied`), the
  person, when the deploy was asked for (available) and when it was decided, written in
  the transaction that approves or denies it. A deploy superseded before anyone decided is
  not a decision.

Both answer one summary (`internal/decision`, `decision.Summary`): decisions in the
window, approved, rejected (changes requested / denied), **first looks** (round 1; every
deploy approval) and how many of those approved (a Review **approved without
changes**), and the **median time to decision**.

| REST route (a person's) | |
|---|---|
| `GET /api/review-decisions?project=&days=` | Review decisions (30 days by default, 1–365) |
| `GET /api/deploy-decisions?project=&days=` | deploy approvals |

High first-look approval with short waits says the tap is a rubber stamp; long waits or
frequent change requests say it is doing work.

## Machine roles

A machine's policy (`protocol.MachinePolicy`, `internal/policy`) names its role, and the
role sets the work classes it runs when `allowed_work` lists none
(`policy.DefaultAllowedWork`):

| Role | Agent work (`chat`, `task`, `issue`) | `pipeline` | `deploy` |
|---|---|---|---|
| `dedicated` (the default, and no policy) | yes | yes | yes (a staging target) |
| `interactive` | yes, held while someone uses the machine | yes | only if `allowed_work` lists it |
| `serving` | never | never | yes |
| `control_only` | no | no | no |

- An explicit `allowed_work` replaces the role's defaults. A serving machine's list may
  hold only `deploy` (`policy.Validate` refuses anything else), and changing a machine's
  role in the UI drops its list so the new role's defaults apply.
- **No override lifts the serving role.** The serving rule in `policy.Check` ignores
  break-glass lifts, so no request, approval or self-approve setting puts an agent session
  or a pipeline run on a production host. A lifted role on a `control_only` machine runs it
  as `dedicated` for the override's duration, as before.
- The hub's placement gate (`internal/controller/placement_gate.go`) and syred both run
  `policy.Check` with the work's class, so every path places pipeline runs only where
  `pipeline` is allowed and deploys only where `deploy` is. Pipeline runs after a merge or
  a push are automatic work: holds, admission and the interactive in-use hold apply to them
  as to issue runs; a run a person starts gets only the policy and an explicit cap.
- Adding a non-`serving` machine to a production environment is refused with a message
  that says why. A staging environment may target a `dedicated` machine.
- Services syred deploys are outside session scopes: the guardrails never shed them, and
  admission counts them as other load ([guardrails.md](guardrails.md#deployed-services)).

## The loop, and who is asked

```
merge on the default branch            (delivery event; a push to a hosted repo; a push
                                        to an external remote, polled)
  -> pipeline run                      (automatic work, placement gate)
  -> release                           (hub, when every bound repo's run passed)
  -> deploy to staging                 (automatic)
  -> deploy to production              (approval card in Decisions, or automatic if the
                                        environment opts out)
  -> health gate                       (syred; failure rolls back with no approval)
  -> checks                            (syred, state changes only)
  -> incident -> bug issue             (hub, deduplicated by fingerprint)
```

- A branch under `syre/` never triggers a pipeline run.
- syred runs each service's checks locally and sends state changes only, with the last 30
  redacted log lines on a failure. A new incident inside a deploy's watch window rolls that
  deploy back first, then files one bug issue (label `incident`, the service's repo bound,
  the check, the log tail and the recent deploys). A repeat of an open fingerprint updates
  its count and files nothing. An incident resolves after the check stays green for a
  while; its issue gets a note and is not closed automatically. An incident that reopens
  on the release that claims to fix it goes to a person (its issue held), not back to
  Autopilot ([Checks and incidents](#checks-and-incidents)).
- **The Orchestrator cannot approve a production deploy**, by the same rule that stops it
  approving an override: no MCP tool does it, and MCP credentials cannot reach the REST
  endpoint. `manage_work action=promote|rollback` requests a deploy; it does not approve
  one.
- **Autopilot takes the bug.** An incident files its issue ready for Autopilot. A
  project whose Autopilot finished by itself (it ran out of work) plays again when an
  incident files an issue or sends a done issue back to the queue, so the fix starts
  without a person; a project a person paused stays paused, and one that never played
  does not start (the issue waits, and the pulse tells the Orchestrator). That Autopilot
  finished is known until the hub restarts.
- **A person still approves Review.** No policy lets an issue deliver without a human
  Approve, incident fixes included. So the loop has two taps: Review, then the production
  deploy. How long each tap took and whether changes were requested are recorded
  ([Decision timing](#decision-timing)), so an autonomy policy (starting with incident
  fixes that pass cross review) can be weighed on data.

Factory features reach the Orchestrator as actions and `inspect` kinds on its existing MCP
tools and as pulse triggers (a failed run on the default branch, an incident opened, a
deploy rolled back, a deploy awaiting approval, a maintenance check tripped), never as
new tools: the MCP schema budget holds.

## Try the loop

M1 by hand, on a workstation that runs the hub and agents plus one Linux VPS (systemd,
any distribution with a user manager), with real agents:

1. **The hub and the workstation.** `syre setup` on the workstation (the hub and its own
   syred, with an agent signed in). The workstation runs agents, pipeline runs and the
   staging environment: its role stays `dedicated`.
2. **Join the VPS as a serving machine.** In the web app, Fleet → Add machine → Manual
   gives a code; on the VPS, as the user the services will run as:
   `syred join https://<hub address> <code>`. Then, from the workstation:
   `syre policy <vps> --set role=serving` (it now refuses agent sessions and pipeline
   runs, whatever an override says, and accepts deploys).
3. **Lingering on the VPS.** Deployed services are that user's systemd units and must
   outlive its sessions: `sudo loginctl enable-linger <user>` once (syred tries
   `loginctl enable-linger` itself and says this when it is refused). Check with
   `loginctl show-user <user> --property=Linger`.
4. **A repo with the two files.** Add a project and its repo (Projects and repos), with a
   remote both machines can reach, delivery `direct` or a PR mode. On the default branch,
   commit `.syre/pipeline.toml` with a `release = true` step that builds a Linux binary
   into a declared artifact, and `.syre/deploy.toml` naming that artifact, how to run it
   (`{bin} …`) and an HTTP health check (examples: [The pipeline file](#the-pipeline-file),
   [The deploy file](#the-deploy-file)). The workstation must be able to build for the
   VPS (`requires = { os = "linux", arch = "amd64" }` places the run on a machine that is).
5. **Environments.** Settings → Environments: `staging` (kind staging, target the
   workstation) and `production` (kind production, target the VPS, approval on); a
   secret set `api` in each if the deploy file names one.
6. **Merge a change.** Create an issue for a small change (or let the Orchestrator plan
   one) with Autopilot playing; when it reaches Review, Approve. The merge starts a
   pipeline run; when it passes, a release is built and deployed to staging by itself.
7. **Approve production.** The approval card appears in Decisions (desktop and phone):
   Approve. The VPS fetches the binary, starts it as `syre-deploy-<project>.production.<service>`
   and gates it on its health check. The Ship view shows each environment's release.
8. **Break it.** Merge a change that passes its health gate but fails afterwards (its
   health endpoint starts answering 500 after a minute, or it logs a line the deploy
   file's `[[service.*.log]]` matches). Within the watch window (10 minutes) the
   incident rolls staging (or production) back, files one bug issue, and Autopilot
   takes it. Review the fix, Approve it, approve its production deploy; once its checks
   stay green for 3 intervals the incident resolves and the issue gets a note (close it
   yourself).

`syred uninstall` on the VPS stops and removes the services it deployed (or
`--keep-deploys` to leave them running, unmanaged).

**M2, with no forge and no registry.** The same, with a repo the hub hosts (Projects and
repos → Hosted by Syre; push to it, [githost.md](githost.md)) and a container service:
the workstation (the builder) needs Podman (or Docker) on Linux; the VPS needs Podman and
`podman-compose` (or Docker with its compose plugin). Commit a `Containerfile`, an
`[[image]]` in `.syre/pipeline.toml`, a compose file, and a `kind = "compose"` service
mapping its compose service to the image ([Compose services](#compose-services)). A push
builds the image and puts it in the hub's registry; staging and production pull it by
digest over their links; the Images dialog (Projects and repos) shows its commit tags.

## State between commits (D1 to D5)

Agreed 2026-12-06 after a study of Zed's DeltaDB. Syre does not build a CRDT engine: its
work is leased, one writer per turn, and the hub is the authority. The primitive is a git
snapshot of a checkout at every turn boundary, and the hub keeps the history:

- **The hub holds the shadow history.** Every repo Syre works in has a bare shadow repo
  on the hub (the git host's bare-repo machinery; no clone URL). After each turn syred
  sends a delta bundle over its link through the blob store; diffs, review, blame, fork,
  machine switch and the epic consolidator read the hub's copy, so they work while the
  machine is asleep.
- **Modular domains**: `internal/snapshot` (D1), `internal/review` (D2: rounds, seen
  state, comments, Change Guides, absorbing the in-memory cross-review), `internal/provenance`
  (D5), each with its own schema file, handler, events and consumer-side interfaces.
- **Bounds**: a per-file and a per-turn cap (skipped files recorded), a 5 s budget per
  repo (no snapshot rather than a blocked turn), managed checkouts only unless a repo opts
  in.
- **Fork, not destructive rewind**: "fork from turn N" starts a new chat at that turn
  (the agent's own session forked where it can, else a deterministic raw-tail replay, no
  summary); "revert files to turn N" stays, behind the merged-branch guard.
- **Machine switch moves the native session first** (the session transfer), falling back
  to the raw-tail replay.
- **Checkout prep is TOML**: `.syre/checkout.toml` (`prepare`, `linked`), read from the
  base commit.
- **MCP**: factory features stay within the Orchestrator's schema budget; agent-side
  lookups prefer the Issue/Worker profile and `inspect` kinds.

| Phase | What it adds |
|---|---|
| D1 Turn snapshots + shadow store (built: [snapshots.md](snapshots.md)) | `gitutil` snapshots with kinds and bounds; before/after per turn in syred's chat manager for every managed checkout; delta bundles to the hub's shadow repos; `internal/snapshot` (rows, diffs between any two snapshots or commits, fork from a turn, revert files, retention) |
| D2 Review domain (built, backend: [review.md](review.md)) | `internal/review`: persisted rounds, seen by blob SHA, inline comments batched into one Request changes, Change Guides, read-only reviewer tools; the review drawer (scope picker, file rail, keyboard stepping) on a virtualized diff view in the Solid app |
| D3 Checkout unification + prep (built: [checkouts.md](checkouts.md)) | one layout `<root>/.syre/checkouts/<issue or task sid>/<repo>` with `git clone --local` instead of `git worktree`; `.syre/checkout.toml` prepare and linked files |
| D4 Machine switch + consolidator (built, backend: [agent-chat.md](agent-chat.md#switching-machines), [epic-consolidator.md](epic-consolidator.md), [snapshots.md](snapshots.md#captures)) | switch an idle chat between machines in place (native session first, raw-tail replay else) with the checkout from the shadow repo; migration through captures and restores of the shadow repo (works with the old machine offline), the transfer channel left with files only; epic consolidator phases 2 to 4 with the integration branch in the shadow repo (no consolidator machine), kept current by merging the default branch's new heads into it |
| D5 Provenance (agent blame) (built, backend: [provenance.md](provenance.md)) | `internal/provenance`: hunks attributed to turns, line fingerprints that survive squash and rebase, computed on the hub against the shadow repo; the work's review comments kept with the merge and shown on their lines; REST and Issue/Worker MCP lookup; gutter blame |

Order: D1, then D2 and D3 together, then D4, then D5.

## Phases

Each phase ships its docs here (or in a focused doc linked from here), token-budget tests
for any new Orchestrator payload, and e2e coverage with the mock driver.

| Phase | What it adds | Done when |
|---|---|---|
| F0 Groundwork | The queue rename; the `serving` role and the `pipeline` and `deploy` work classes in policy, the placement gate and the machine policy UI; this document | Build and tests green; nothing calls the queue a pipeline |
| F1 Pipelines (built) | `internal/pipeline` (TOML schema, parser, `needs` ordering); the runner moves out of the chat gate into `internal/worker/pipeline`; the gate runs from the file; pipeline runs on a commit (`pipeline.run`, `pipeline.step`, `pipeline.result`, spooled), triggered by delivery; `inspect kind=pipeline`; run list in the web app ([Pipeline runs](#pipeline-runs)) | A merge starts a run on an eligible machine; a failing step shows a digest under 250 tokens |
| F2 Blobs and artifacts (built) | `internal/blob` (disk store under `<home>/blobs/sha256/`); `PUT`/`GET /api/blobs/{digest}`; artifacts uploaded over the link after a passing run, recorded with its end; retention of artifacts, runs and blobs ([Blobs and artifacts](#blobs-and-artifacts)) | A release step's binary is in the blob store and downloadable by digest |
| F3 Deploy (built: [Deploys](#deploys), [The applier](#the-applier)) | Environments, targets, secret sets, releases, deploys; `internal/deploy` and the syred applier (`internal/worker/deploy`: release directories, systemd user units, health gate, rollback); `deploy.*` messages; the production approval card | A merged change reaches staging by itself and production after one tap; a failed health gate rolls back |
| F4 Checks and incidents (built: [Checks and incidents](#checks-and-incidents), [The Ship view](#the-ship-view), [Decision timing](#decision-timing)) | `check.state`; incidents by fingerprint; rollback in the watch window; bug issues; the loop guard; pulse triggers; a minimal Ship view; decision timing; retention of releases, deploys and incidents; `syred uninstall` stops deployed services | A broken release on a VPS is rolled back, files one bug, is fixed by Autopilot, and the incident resolves after Review and one approval |
| F5 Git host (built: [githost.md](githost.md)) | Bare repos in the hub over smart HTTP and SSH (`golang.org/x/crypto/ssh`, no shell); hosted repos have no URL identity; `syre backup` / `syre restore`; a mirror of a repo on a machine, synced over its link | A project with no external remote is cloned, worked on by two machines, delivered and built using only the hub |
| F6 Registry and containers (built: [registry.md](registry.md), [Images](#images), [Compose services](#compose-services)) | `/v2/` over the blob store, conformance in CI; Syre's OCI client; blob GC by mark and sweep; `[[image]]` builds pushed over the link into the hub's registry; `compose` services pinned by digest, pulled over the link | A container service is built, stored, deployed and monitored with no external forge or registry |
| F7 Runbooks and maintenance (built: [runbooks.md](runbooks.md), [maintenance.md](maintenance.md)) | `.syre/host.toml` (check, apply, check; privileged steps under a per-environment grant); runbooks proven on a disposable guest; threshold checks on a schedule, run by hub timers, filing one issue per check and target | A fresh VPS is taken from bare to serving by a reviewed runbook |
| F8 Adapters (built: [trackers.md](trackers.md), [forges.md](forges.md), [External CI](#external-ci-and-the-release-gate), [githost.md](githost.md#pushes-made-outside-syre), [registry.md](registry.md#external-registries), [alerts.md](alerts.md), [blobs.md](blobs.md), [gitops.md](gitops.md), [runbooks.md](runbooks.md#opentofu-steps)) | Trackers (GitHub Issues, Linear, Jira), Bitbucket, commit checks from external CI and the release gate on them, ref polling; external registries (GHCR, Docker Hub, ECR, GAR: pushes and pinned pulls); alert sources (Alertmanager, Datadog, Grafana) into incidents; S3-compatible and Cloud Storage blob stores; `gitops` environments (Argo CD, Flux); OpenTofu runbook steps | Each on demand |

## Risks

| Risk | Mitigation |
|---|---|
| An agent edits `.syre/` to pass its own gate or redirect a deploy | Base-commit pipeline, flagged digest, forced review; targets and approval live in the hub |
| A deployed service is shed by the memory watchdog | Deployed services are outside session scopes and never shed, with a test |
| The hub becomes the only copy of code and artifacts | Backup and mirror ship with the git host |
| Secrets reach an agent | Secret sets go only from hub to the target syred at apply time; never in packets, digests or checkouts; a test asserts it |
| An incident storm files many issues | Fingerprint dedupe, one issue per open incident, a per-project cap on open incident issues |
| Auto-fix loops (fix deploys, fails, files, fixes) | Rollback first; an incident reopened by the release that claimed to fix it goes to Decisions, not back to Autopilot |
| The MCP schema budget (2,500 tokens) | Factory features are actions and `inspect` kinds on existing tools; the budget test runs every phase |
| An agent session starves a production service | Production targets must be `serving`, and no override lifts that role |
| Windows and macOS deploy targets | Linux only, compose services included; stated here |
