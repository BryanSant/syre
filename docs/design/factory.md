# Software factory: build, ship and operate (design)

Status: groundwork (F0) built; the rest is design. Syre already plans and builds: the
Orchestrator splits work into issues, Autopilot runs them, the verify gate and Review
check them, delivery merges them. This document covers what comes after the merge: a
pipeline run on the commit, its artifacts, a deploy, checks on the running service, and an
incident that files its own bug issue, so the loop closes:

```
issue -> agent -> gate -> review -> merge -> pipeline run -> artifact -> deploy (health gate,
rollback) -> checks -> incident -> bug issue -> (back to the start)
```

The first slice runs that whole loop on a workstation plus one cheap Linux VPS with
builtins only. Git hosting, an OCI registry, host provisioning and third-party adapters
come after it.

## Decisions

- **Hub-native core plus adapters.** The hub's SQLite is the source of truth. There are no
  symmetric driver interfaces for trackers, CI, registries and alerting; a third party is a
  sync adapter or a thin client. An interface is added only where two real implementations
  exist (the blob store, with disk and S3).
- **syred applies, agents author.** Only deterministic syred code touches a production
  host. Agents write and test pipeline files, deploy files and runbooks in a worktree, and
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
  **queue**: the Queue rail, `/api/queue`, `QueueItem`.
- **Kubernetes stays a handoff.** A `gitops` deployer commits an image digest to a
  manifests repo for ArgoCD or Flux; Syre has no cluster client.
- **Linux targets first.** Deploy targets are Linux (systemd user units) until container
  services; Windows and macOS targets are not planned yet.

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
| Runbook | `.syre/host.toml` in a repo | Idempotent host preparation steps that syred applies |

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
```

- Steps without `release = true` are the **verification gate**. They run in the agent's
  worktree when a turn ends and feed self-repair ([autopilot.md](autopilot.md),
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
- The pipeline file replaces the project and repo `verify_cmd` fields, which are deleted.
  `issues.verify_cmd` stays: it runs as a focused extra step (named `issue`) before the
  pipeline's gate steps, because it lets the Orchestrator narrow a check to the issue.
  With neither a pipeline nor a `verify_cmd` there is no gate.

**Parsing** (`internal/pipeline`, `Parse`). Unknown keys are refused, so a misspelt key
cannot silently drop a check, and every problem is reported at once: a step without a
name or with a duplicate one, an empty `run`, `needs` naming an unknown step or the step
itself, a gate step that needs a release step, a cycle (named `a -> b -> a`), and an
artifact or Containerfile path that is absolute or leaves the repo. Steps run in `needs`
order, otherwise in file order; that order is deterministic. The text is at most 64 KiB.

**Running** (`internal/worker/pipeline`, `Run`). A step is a name, a shell command, a
working directory, extra environment and a timeout. Steps run in order under the machine's
guardrails (and the project's container, when it names one), each in its own process group
that is killed when it runs over. The first failing step stops the run. Output is redacted,
capped at 256 KiB per step and parsed for test results; the result has each step's exit,
duration, output and failing tests, and a digest (`protocol.DigestVerify`: the failing
step's command, name and exit, test counts summed).

**An agent cannot weaken its own gate.** syred reads each repo's pipeline from the
worktree's base commit (`git show <base>:.syre/pipeline.toml`), never from the working
tree. While the run leaves `.syre/` alone that is the worktree's own file. When the run's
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

## The deploy file

```toml
# .syre/deploy.toml
[service.api]
kind = "binary"                      # binary | compose | static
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
```

Machine names, environments and approval policy are not in this file. An agent with a
worktree can change how a service runs, which is reviewed like any code. It cannot change
where it runs or who approves it. Secret sets go from the hub to the target syred at apply
time only, written `0600`; they never appear in a packet, digest, worktree, log or MCP
payload.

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
  `pipeline` is allowed and deploys only where `deploy` is. Pipeline runs are automatic
  work: holds, admission and the interactive in-use hold apply to them as to issue runs.
- Adding a non-`serving` machine to a production environment is refused with a message
  that says why. A staging environment may target a `dedicated` machine.
- Services syred deploys are outside session scopes: the guardrails never shed them, and
  admission counts them as other load.

## The loop, and who is asked

```
merge on the default branch            (delivery event; a polled ref change later)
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
  while; its issue gets a note and is not closed automatically.
- **The Orchestrator cannot approve a production deploy**, by the same rule that stops it
  approving an override: no MCP tool does it, and MCP credentials cannot reach the REST
  endpoint. `manage_work action=promote|rollback` requests a deploy; it does not approve
  one.
- **A person still approves Review.** No policy lets an issue deliver without a human
  Approve, incident fixes included. So the loop has two taps: Review, then the production
  deploy. How long each tap took and whether changes were requested are recorded, so an
  autonomy policy (starting with incident fixes that pass cross review) can be weighed on
  data.

Factory features reach the Orchestrator as actions and `inspect` kinds on its existing MCP
tools and as pulse triggers (a failed run on the default branch, an incident opened, a
deploy rolled back, a deploy awaiting approval), never as new tools: the MCP schema
budget holds.

## Phases

Each phase ships its docs here (or in a focused doc linked from here), token-budget tests
for any new Orchestrator payload, and e2e coverage with the mock driver.

| Phase | What it adds | Done when |
|---|---|---|
| F0 Groundwork | The queue rename; the `serving` role and the `pipeline` and `deploy` work classes in policy, the placement gate and the machine policy UI; this document | Build and tests green; nothing calls the queue a pipeline |
| F1 Pipelines | `internal/pipeline` (TOML schema, parser, `needs` ordering); the runner moves out of the chat gate into `internal/worker/pipeline`; the gate runs from the file; pipeline runs on a commit (`pipeline.run`, `pipeline.step`, `pipeline.result`, spooled), triggered by delivery; `inspect kind=pipeline`; run list in the web app | A merge starts a run on an eligible machine; a failing step shows a digest under 250 tokens |
| F2 Blobs and artifacts | `internal/blob` (disk store under `<home>/blobs/sha256/`); `PUT`/`GET /api/blobs/{digest}`; artifacts uploaded after a passing run; retention | A release step's binary is in the blob store and downloadable by digest |
| F3 Deploy | Environments, targets, secret sets, releases, deploys; `internal/deploy` and the syred applier (`internal/worker/deploy`: release directories, systemd user units, health gate, rollback); `deploy.*` messages; the production approval card | A merged change reaches staging by itself and production after one tap; a failed health gate rolls back |
| F4 Checks and incidents | `check.state`; incidents by fingerprint; rollback in the watch window; bug issues; pulse triggers; a minimal Ship view | A broken release on a VPS is rolled back, files one bug, is fixed by Autopilot, and the incident resolves after Review and one approval |
| F5 Git host | Bare repos in the hub over smart HTTP and SSH (`golang.org/x/crypto/ssh`, no shell); hosted repos have no URL identity; backup and mirror | A project with no external remote is cloned, worked on by two machines, delivered and built using only the hub |
| F6 Registry and containers | `/v2/` over the blob store; `[[image]]` steps; `compose` services pinned by digest; blob GC | A container service is built, stored, deployed and monitored with no external forge or registry |
| F7 Runbooks and maintenance | `.syre/host.toml` (check, apply, check; privileged steps under a per-environment grant); runbooks proven on a disposable guest; threshold checks on a schedule | A fresh VPS is taken from bare to serving by a reviewed runbook |
| F8 Adapters | Trackers (GitHub Issues, Linear, Jira), Bitbucket, commit checks from external CI, ref polling, external registries, alert sources, S3 and GCS blob backends, `gitops` deployer | Each on demand |

## Risks

| Risk | Mitigation |
|---|---|
| An agent edits `.syre/` to pass its own gate or redirect a deploy | Base-commit pipeline, flagged digest, forced review; targets and approval live in the hub |
| A deployed service is shed by the memory watchdog | Deployed services are outside session scopes and never shed, with a test |
| The hub becomes the only copy of code and artifacts | Backup and mirror ship with the git host |
| Secrets reach an agent | Secret sets go only from hub to the target syred at apply time; never in packets, digests or worktrees; a test asserts it |
| An incident storm files many issues | Fingerprint dedupe, one issue per open incident, a per-project cap on open incident issues |
| Auto-fix loops (fix deploys, fails, files, fixes) | Rollback first; an incident reopened by the release that claimed to fix it goes to Decisions, not back to Autopilot |
| The MCP schema budget (2,500 tokens) | Factory features are actions and `inspect` kinds on existing tools; the budget test runs every phase |
| An agent session starves a production service | Production targets must be `serving`, and no override lifts that role |
| Windows and macOS deploy targets | Linux only through container services; stated here |
